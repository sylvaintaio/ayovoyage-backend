// Package access : droits du personnel réglables par la compagnie (par rôle et par personne).
package access

import (
	"context"
	"net/http"
	"slices"

	"github.com/danielgtaylor/huma/v2"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"busvoyage/internal/auth"
	"busvoyage/internal/platform/apix"
	"busvoyage/internal/platform/database"
	"busvoyage/internal/store"
)

const tag = "Admin — Rôles et droits"

type Handler struct {
	DB *database.DB
}

// Load complète le membre du personnel avec ses droits effectifs. Relu à chaque requête :
// un droit retiré l'est immédiatement, sans attendre la fin de la session.
func (h *Handler) Load(ctx context.Context, p *auth.Principal) error {
	if h.DB == nil || !p.IsStaff() {
		return nil
	}
	if p.Role == auth.RoleCompanyAdmin {
		p.Perms = auth.EffectivePermissions(p.Role)
		return nil
	}
	return h.DB.Tx(ctx, p.Tenant(), func(_ pgx.Tx, q *store.Queries) error {
		var err error
		p.Perms, err = effective(ctx, q, p.CompanyID, p.ID, p.Role)
		return err
	})
}

func effective(ctx context.Context, q *store.Queries, companyID, staffID uuid.UUID, role string) (map[string]bool, error) {
	rows, err := q.ListEffectiveOverrides(ctx, store.ListEffectiveOverridesParams{CompanyID: companyID, Role: role, StaffID: staffID})
	if err != nil {
		return nil, err
	}
	o := make([]auth.Override, len(rows))
	for i, r := range rows {
		o[i] = auth.Override{Permission: r.Permission, Allowed: r.Allowed}
	}
	return auth.EffectivePermissions(role, o...), nil
}

// ---------------------------------------------------------------- DTO

type PermissionInfo struct {
	Code        string `json:"code"`
	Group       string `json:"group"`
	Label       string `json:"label"`
	Description string `json:"description"`
	Sensitive   bool   `json:"sensitive" doc:"Jamais accordé aux rôles de l'application Agent (sans double authentification)"`
}

type RolePermissions struct {
	Role        string   `json:"role"`
	Permissions []string `json:"permissions" doc:"Droits accordés"`
	Defaults    []string `json:"defaults" doc:"Droits d'origine du rôle"`
	Forbidden   []string `json:"forbidden" doc:"Droits qui ne peuvent pas être accordés à ce rôle"`
	Editable    bool     `json:"editable" doc:"Faux pour l'administrateur, qui garde tous les droits"`
}

type PermissionMatrix struct {
	Permissions []PermissionInfo  `json:"permissions"`
	Roles       []RolePermissions `json:"roles"`
}

type StaffPermissions struct {
	StaffID   uuid.UUID `json:"staff_id"`
	Role      string    `json:"role"`
	Inherited []string  `json:"inherited" doc:"Droits de son rôle"`
	Granted   []string  `json:"granted" doc:"Droits ajoutés à cette personne"`
	Revoked   []string  `json:"revoked" doc:"Droits retirés à cette personne"`
	Effective []string  `json:"effective" doc:"Droits réellement applicables"`
	Forbidden []string  `json:"forbidden" doc:"Droits qui ne peuvent pas être accordés à ce rôle"`
}

// List renvoie les droits accordés, dans l'ordre du catalogue.
func List(perms map[string]bool) []string {
	out := []string{}
	for _, p := range auth.Permissions {
		if perms[p.Code] {
			out = append(out, p.Code)
		}
	}
	return out
}

func forbidden(role string) []string {
	out := []string{}
	for _, p := range auth.Permissions {
		if !auth.Grantable(role, p) {
			out = append(out, p.Code)
		}
	}
	return out
}

// check refuse un droit inconnu, ou sensible pour un rôle sans double authentification.
func check(role string, granted []string) error {
	for _, code := range granted {
		p, ok := auth.PermissionByCode(code)
		if !ok {
			return huma.Error422UnprocessableEntity("Droit inconnu : " + code)
		}
		if !auth.Grantable(role, p) {
			return huma.Error422UnprocessableEntity("« " + p.Label + " » ne peut pas être accordé à ce rôle : il n'utilise pas la double authentification")
		}
	}
	return nil
}

func loadMatrix(ctx context.Context, q *store.Queries, companyID uuid.UUID) (PermissionMatrix, error) {
	out := PermissionMatrix{Permissions: []PermissionInfo{}, Roles: []RolePermissions{}}
	for _, p := range auth.Permissions {
		out.Permissions = append(out.Permissions, PermissionInfo{Code: p.Code, Group: p.Group, Label: p.Label,
			Description: p.Description, Sensitive: p.Sensitive})
	}
	rows, err := q.ListRolePermissions(ctx, companyID)
	if err != nil {
		return out, err
	}
	byRole := map[string][]auth.Override{}
	for _, r := range rows {
		byRole[r.Role] = append(byRole[r.Role], auth.Override{Permission: r.Permission, Allowed: r.Allowed})
	}
	for _, role := range auth.AllRoles {
		out.Roles = append(out.Roles, RolePermissions{Role: role, Permissions: List(auth.EffectivePermissions(role, byRole[role]...)),
			Defaults: List(auth.EffectivePermissions(role)), Forbidden: forbidden(role), Editable: role != auth.RoleCompanyAdmin})
	}
	return out, nil
}

func loadStaff(ctx context.Context, q *store.Queries, p auth.Principal, id uuid.UUID) (StaffPermissions, error) {
	out := StaffPermissions{StaffID: id, Granted: []string{}, Revoked: []string{}}
	st, err := q.GetStaff(ctx, id)
	if err != nil || st.CompanyID != p.CompanyID {
		return out, apix.NotFound("Compte")
	}
	out.Role, out.Forbidden = st.Role, forbidden(st.Role)
	// Droits du rôle seul : identifiant nul, donc aucune exception personnelle.
	role, err := effective(ctx, q, p.CompanyID, uuid.Nil, st.Role)
	if err != nil {
		return out, err
	}
	all, err := effective(ctx, q, p.CompanyID, id, st.Role)
	if err != nil {
		return out, err
	}
	out.Inherited, out.Effective = List(role), List(all)
	rows, err := q.ListStaffPermissions(ctx, store.ListStaffPermissionsParams{CompanyID: p.CompanyID, StaffID: id})
	for _, r := range rows {
		if r.Allowed {
			out.Granted = append(out.Granted, r.Permission)
		} else {
			out.Revoked = append(out.Revoked, r.Permission)
		}
	}
	return out, err
}

// ---------------------------------------------------------------- Routes

func (h *Handler) Register(api huma.API) {
	huma.Register(api, apix.Op("list-permissions", http.MethodGet, "/v1/admin/permissions", tag,
		"Droits de chaque rôle", apix.Staff, auth.RoleCompanyAdmin),
		func(ctx context.Context, _ *struct{}) (*struct{ Body PermissionMatrix }, error) {
			p := auth.MustFromContext(ctx)
			out := &struct{ Body PermissionMatrix }{}
			err := h.DB.Tx(ctx, p.Tenant(), func(_ pgx.Tx, q *store.Queries) error {
				var err error
				out.Body, err = loadMatrix(ctx, q, p.CompanyID)
				return err
			})
			return out, apix.Err(err)
		})

	huma.Register(api, apix.WithDescription(apix.RequireFreshMFA(apix.Op("update-role-permissions", http.MethodPut,
		"/v1/admin/roles/{role}/permissions", tag, "Régler les droits d'un rôle", apix.Staff, auth.RoleCompanyAdmin)),
		"Liste complète des droits accordés au rôle. Effet immédiat pour toutes les personnes de ce rôle, "+
			"sauf leurs exceptions personnelles. Envoyer `defaults` rétablit les droits d'origine."),
		func(ctx context.Context, in *struct {
			Role string `path:"role" enum:"agency_manager,cashier,boarding_agent,driver,parcel_agent,finance"`
			Body struct {
				Permissions []string `json:"permissions" maxItems:"100"`
			}
		}) (*struct{ Body PermissionMatrix }, error) {
			p := auth.MustFromContext(ctx)
			wanted := in.Body.Permissions
			if err := check(in.Role, wanted); err != nil {
				return nil, err
			}
			out := &struct{ Body PermissionMatrix }{}
			err := h.DB.Tx(ctx, p.Tenant(), func(_ pgx.Tx, q *store.Queries) error {
				before, err := effective(ctx, q, p.CompanyID, uuid.Nil, in.Role)
				if err != nil {
					return err
				}
				if err := q.DeleteRolePermissions(ctx, store.DeleteRolePermissionsParams{CompanyID: p.CompanyID, Role: in.Role}); err != nil {
					return err
				}
				defaults := auth.EffectivePermissions(in.Role)
				for _, perm := range auth.Permissions {
					allowed := slices.Contains(wanted, perm.Code)
					if allowed == defaults[perm.Code] {
						continue // droit d'origine : rien à enregistrer
					}
					if err := q.InsertRolePermission(ctx, store.InsertRolePermissionParams{CompanyID: p.CompanyID, Role: in.Role,
						Permission: perm.Code, Allowed: allowed, UpdatedBy: &p.ID}); err != nil {
						return err
					}
				}
				if out.Body, err = loadMatrix(ctx, q, p.CompanyID); err != nil {
					return err
				}
				return apix.Audit(ctx, q, &p.CompanyID, "role.permissions_updated", "role", in.Role,
					map[string]any{"permissions": List(before)}, map[string]any{"permissions": wanted})
			})
			return out, apix.Err(err)
		})

	huma.Register(api, apix.Op("get-staff-permissions", http.MethodGet, "/v1/admin/staff/{id}/permissions", tag,
		"Droits d'une personne", apix.Staff, auth.RoleCompanyAdmin),
		func(ctx context.Context, in *struct {
			ID uuid.UUID `path:"id"`
		}) (*struct{ Body StaffPermissions }, error) {
			p := auth.MustFromContext(ctx)
			out := &struct{ Body StaffPermissions }{}
			err := h.DB.Tx(ctx, p.Tenant(), func(_ pgx.Tx, q *store.Queries) error {
				var err error
				out.Body, err = loadStaff(ctx, q, p, in.ID)
				return err
			})
			return out, apix.Err(err)
		})

	huma.Register(api, apix.WithDescription(apix.RequireFreshMFA(apix.Op("update-staff-permissions", http.MethodPut,
		"/v1/admin/staff/{id}/permissions", tag, "Régler les exceptions d'une personne", apix.Staff, auth.RoleCompanyAdmin)),
		"`granted` et `revoked` s'ajoutent aux droits de son rôle et l'emportent sur eux. Listes vides : droits du rôle seul."),
		func(ctx context.Context, in *struct {
			ID   uuid.UUID `path:"id"`
			Body struct {
				Granted []string `json:"granted" maxItems:"100"`
				Revoked []string `json:"revoked" maxItems:"100"`
			}
		}) (*struct{ Body StaffPermissions }, error) {
			p := auth.MustFromContext(ctx)
			out := &struct{ Body StaffPermissions }{}
			err := h.DB.Tx(ctx, p.Tenant(), func(_ pgx.Tx, q *store.Queries) error {
				before, err := loadStaff(ctx, q, p, in.ID)
				if err != nil {
					return err
				}
				if before.Role == auth.RoleCompanyAdmin {
					return huma.Error422UnprocessableEntity("Un administrateur garde tous les droits")
				}
				if err := check(before.Role, in.Body.Granted); err != nil {
					return err
				}
				if err := q.DeleteStaffPermissions(ctx, store.DeleteStaffPermissionsParams{CompanyID: p.CompanyID, StaffID: in.ID}); err != nil {
					return err
				}
				for _, perm := range auth.Permissions {
					granted, revoked := slices.Contains(in.Body.Granted, perm.Code), slices.Contains(in.Body.Revoked, perm.Code)
					if granted && revoked {
						return huma.Error422UnprocessableEntity("« " + perm.Label + " » est à la fois ajouté et retiré")
					}
					if !granted && !revoked {
						continue
					}
					if err := q.InsertStaffPermission(ctx, store.InsertStaffPermissionParams{CompanyID: p.CompanyID, StaffID: in.ID,
						Permission: perm.Code, Allowed: granted, UpdatedBy: &p.ID}); err != nil {
						return err
					}
				}
				if out.Body, err = loadStaff(ctx, q, p, in.ID); err != nil {
					return err
				}
				return apix.Audit(ctx, q, &p.CompanyID, "staff.permissions_updated", "staff", in.ID.String(),
					map[string]any{"granted": before.Granted, "revoked": before.Revoked},
					map[string]any{"granted": out.Body.Granted, "revoked": out.Body.Revoked})
			})
			return out, apix.Err(err)
		})
}
