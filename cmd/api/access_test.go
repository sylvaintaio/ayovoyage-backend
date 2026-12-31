package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"

	"busvoyage/internal/auth"
	"busvoyage/internal/config"
	"busvoyage/internal/jobs"
	"busvoyage/internal/notify"
	"busvoyage/internal/platform/database"
	"busvoyage/internal/seed"
	"busvoyage/internal/segment"
	"busvoyage/internal/store"
	"busvoyage/internal/testdb"
)

func testConfig() config.Config {
	return config.Config{Env: "development", JWTSecret: bytes.Repeat([]byte("s"), 32), AccessTokenTTL: 15 * time.Minute,
		DefaultCountryCode: "229", PaymentProviders: []string{"mock"}, PublicAPIURL: "http://localhost", BrandName: "Test",
		EmailDriver: "log", SMS: config.SMSConfig{Driver: "log"}}
}

// Aucune régression : les droits par défaut donnent exactement les accès déclarés avant les droits réglables.
func TestDefaultPermissionsMatchDeclaredRoles(t *testing.T) {
	a, _, err := build(context.Background(), testConfig(), nil)
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	check := func(op *huma.Operation) {
		if op == nil {
			return
		}
		access, ok := auth.Operations[op.OperationID]
		if !ok {
			return
		}
		seen[op.OperationID] = true
		declared, _ := op.Metadata["roles"].([]string)
		for _, role := range auth.AllRoles {
			p := auth.Principal{Type: auth.SubjectStaff, ID: uuid.New(), Role: role}
			got, _ := p.CanCall(op.OperationID)
			if want := slices.Contains(declared, role); got != want {
				t.Errorf("%s : %s autorisé = %v, attendu %v", op.OperationID, role, got, want)
			}
		}
		perm, ok := auth.PermissionByCode(access.Perm)
		if !ok {
			t.Errorf("%s : droit %q absent du catalogue", op.OperationID, access.Perm)
		}
		if fresh, _ := op.Metadata["fresh_mfa"].(bool); fresh && !perm.Sensitive {
			t.Errorf("%s exige un code récent : le droit %s doit être sensible", op.OperationID, perm.Code)
		}
	}
	for _, item := range a.api.OpenAPI().Paths {
		for _, op := range []*huma.Operation{item.Get, item.Post, item.Put, item.Delete, item.Patch} {
			check(op)
		}
	}
	for id := range auth.Operations {
		if !seen[id] {
			t.Errorf("opération inconnue dans la table des droits : %s", id)
		}
	}
	for _, p := range auth.Permissions {
		for _, role := range p.Defaults {
			if !auth.Grantable(role, p) {
				t.Errorf("%s : accordé par défaut à %s alors qu'il est sensible", p.Code, role)
			}
		}
	}
}

type api struct {
	t      *testing.T
	h      http.Handler
	db     *database.DB
	issuer *auth.TokenIssuer
}

func (a *api) call(p auth.Principal, method, path string, body any, device ...string) (int, map[string]any) {
	a.t.Helper()
	tok, _, err := a.issuer.Issue(p)
	if err != nil {
		a.t.Fatal(err)
	}
	var raw []byte
	if body != nil {
		raw, _ = json.Marshal(body)
	}
	req := httptest.NewRequest(method, path, bytes.NewReader(raw))
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Content-Type", "application/json")
	if len(device) > 0 {
		req.Header.Set("X-Device-ID", device[0])
	}
	w := httptest.NewRecorder()
	a.h.ServeHTTP(w, req)
	out := map[string]any{}
	if s := strings.TrimSpace(w.Body.String()); strings.HasPrefix(s, "[") {
		var list []any
		_ = json.Unmarshal([]byte(s), &list)
		out["list"] = list
	} else {
		_ = json.Unmarshal([]byte(s), &out)
	}
	return w.Code, out
}

func (a *api) want(code int, p auth.Principal, method, path string, body any, device ...string) map[string]any {
	a.t.Helper()
	got, out := a.call(p, method, path, body, device...)
	if got != code {
		a.t.Fatalf("%s %s : %d, attendu %d (%v)", method, path, got, code, out["detail"])
	}
	return out
}

func newAPI(t *testing.T) *api {
	db := testdb.New(t)
	cfg := testConfig()
	built, _, err := build(context.Background(), cfg, db)
	if err != nil {
		t.Fatal(err)
	}
	return &api{t: t, h: built.handler, db: db, issuer: auth.NewTokenIssuer(cfg.JWTSecret, cfg.AccessTokenTTL)}
}

func (a *api) staff(email string) auth.Principal {
	a.t.Helper()
	id := testdb.One[uuid.UUID](a.t, a.db, "SELECT id FROM staff_users WHERE email = $1", email)
	now := time.Now()
	return auth.Principal{Type: auth.SubjectStaff, ID: id, MFAAt: &now,
		CompanyID: testdb.One[uuid.UUID](a.t, a.db, "SELECT company_id FROM staff_users WHERE id = $1", id),
		AgencyID:  testdb.One[*uuid.UUID](a.t, a.db, "SELECT agency_id FROM staff_users WHERE id = $1", id),
		Role:      testdb.One[string](a.t, a.db, "SELECT role FROM staff_users WHERE id = $1", id)}
}

func (a *api) hire(email, role, city string) auth.Principal {
	a.t.Helper()
	testdb.Exec(a.t, a.db, `INSERT INTO staff_users (company_id, agency_id, email, password_hash, full_name, role)
		SELECT a.company_id, a.id, $1, 'x', 'Test ' || $2, $2 FROM agencies a JOIN cities c ON c.id = a.city_id WHERE c.slug = $3 LIMIT 1`,
		email, role, city)
	return a.staff(email)
}

// departure : départ programmé d'une ligne à plusieurs arrêts si la ville en a (sinon le résultat dépendrait de l'heure du test).
func (a *api) departure(from string, offset int) uuid.UUID {
	a.t.Helper()
	return testdb.One[uuid.UUID](a.t, a.db, `SELECT d.id FROM departures d JOIN routes r ON r.id = d.route_id
		JOIN agencies a ON a.id = r.origin_agency_id JOIN cities c ON c.id = a.city_id
		WHERE c.slug = $1 AND d.status = 'scheduled' AND d.departure_at > now() + interval '30 hours'
		ORDER BY EXISTS (SELECT 1 FROM departure_stops s WHERE s.departure_id = d.id AND s.seq >= 5) DESC, d.departure_at OFFSET $2 LIMIT 1`, from, offset)
}

func TestAgencyScope(t *testing.T) {
	a := newAPI(t)
	admin, chief := a.staff(seed.AdminEmail), a.hire("chef@test.bj", auth.RoleAgencyManager, "cotonou")
	mine, other := a.departure("cotonou", 0), a.departure("parakou", 0)
	path := func(id uuid.UUID, s string) string { return "/v1/admin/departures/" + id.String() + s }

	a.want(200, chief, "GET", path(other, ""), nil) // consultation inchangée
	quota := map[string]any{"seats": 3}
	a.want(200, chief, "PUT", path(mine, "/onboard-quota"), quota)
	a.want(403, chief, "PUT", path(other, "/onboard-quota"), quota)
	a.want(200, admin, "PUT", path(other, "/onboard-quota"), quota)

	update := func(id uuid.UUID) map[string]any {
		return map[string]any{"base_price": 8000,
			"departure_at": testdb.One[time.Time](t, a.db, "SELECT departure_at FROM departures WHERE id = $1", id)}
	}
	a.want(200, chief, "PUT", path(mine, ""), update(mine))
	a.want(403, chief, "PUT", path(other, ""), update(other))

	seat := func(id uuid.UUID) uuid.UUID {
		return testdb.One[uuid.UUID](t, a.db, `SELECT c.id FROM seat_layout_cells c JOIN departures d ON d.layout_id = c.layout_id
			WHERE d.id = $1 AND c.kind = 'seat' ORDER BY c.row_index, c.col_index LIMIT 1`, id)
	}
	a.want(204, chief, "POST", path(mine, "/blocked-seats"), map[string]any{"seat_id": seat(mine)})
	a.want(204, chief, "DELETE", path(mine, "/blocked-seats/"+seat(mine).String()), nil)
	a.want(403, chief, "POST", path(other, "/blocked-seats"), map[string]any{"seat_id": seat(other)})
	a.want(403, chief, "DELETE", path(other, "/blocked-seats/"+seat(other).String()), nil)

	route := func(id uuid.UUID) uuid.UUID {
		return testdb.One[uuid.UUID](t, a.db, "SELECT route_id FROM departures WHERE id = $1", id)
	}
	bus := testdb.One[uuid.UUID](t, a.db, "SELECT bus_id FROM departures WHERE id = $1", mine)
	create := func(id uuid.UUID, days int) map[string]any {
		return map[string]any{"route_id": route(id), "bus_id": bus, "departure_at": time.Now().AddDate(0, 0, days)}
	}
	a.want(201, chief, "POST", "/v1/admin/departures", create(mine, 40))
	a.want(403, chief, "POST", "/v1/admin/departures", create(other, 45))
	schedule := func(id uuid.UUID) map[string]any {
		return map[string]any{"route_id": route(id), "bus_id": bus, "time": "03:00", "dry_run": true}
	}
	a.want(201, chief, "POST", "/v1/admin/departure-schedules", schedule(mine))
	a.want(403, chief, "POST", "/v1/admin/departure-schedules", schedule(other))
	a.want(403, chief, "POST", "/v1/admin/departures/recurring", map[string]any{"route_id": route(other), "bus_id": bus, "time": "03:00",
		"from_date": time.Now().AddDate(0, 0, 50).Format(time.DateOnly), "to_date": time.Now().AddDate(0, 0, 51).Format(time.DateOnly), "dry_run": true})

	// Réservations : l'agence n'annule que ce qui la concerne.
	sell := func(dep uuid.UUID, agency *uuid.UUID) string {
		return a.want(201, admin, "POST", "/v1/admin/bookings", map[string]any{"departure_id": dep, "contact_name": "Awa D",
			"passengers": []map[string]any{{"name": "Awa D"}}, "agency_id": agency})["id"].(string)
	}
	parakou := testdb.One[uuid.UUID](t, a.db, "SELECT r.origin_agency_id FROM routes r WHERE r.id = $1", route(other))
	reason := map[string]any{"reason": "erreur de saisie"}
	b1, b2 := sell(mine, chief.AgencyID), sell(other, &parakou)
	a.want(200, chief, "POST", "/v1/admin/bookings/"+b1+"/cancel", reason)
	a.want(403, chief, "POST", "/v1/admin/bookings/"+b2+"/cancel", reason)
	a.want(200, admin, "POST", "/v1/admin/bookings/"+b2+"/cancel", reason)
	if n := len(a.want(200, admin, "GET", "/v1/admin/refunds", nil)["list"].([]any)); n != 2 {
		t.Errorf("remboursements vus par l'administrateur : %d, attendu 2", n)
	}
	if n := len(a.want(200, chief, "GET", "/v1/admin/refunds", nil)["list"].([]any)); n != 1 {
		t.Errorf("remboursements vus par le chef d'agence : %d, attendu 1", n)
	}
	foreign := testdb.One[uuid.UUID](t, a.db, "SELECT id FROM refunds WHERE booking_id = $1", b2)
	a.want(403, chief, "POST", "/v1/admin/refunds/"+foreign.String()+"/decision", map[string]any{"approve": false})

	cancel := map[string]any{"status": "cancelled"}
	a.want(403, chief, "POST", path(other, "/status"), cancel)
	a.want(200, chief, "POST", path(mine, "/status"), cancel)

	// Terminaux : seulement ceux de son équipe.
	far := a.hire("agent.parakou@test.bj", auth.RoleBoardingAgent, "parakou")
	a.want(403, chief, "POST", "/v1/admin/devices", map[string]any{"staff_id": far.ID, "name": "Téléphone"})
	a.want(201, admin, "POST", "/v1/admin/devices", map[string]any{"staff_id": far.ID, "name": "Téléphone"})
	if n := len(a.want(200, chief, "GET", "/v1/admin/devices", nil)["list"].([]any)); n != 1 {
		t.Errorf("terminaux vus par le chef d'agence : %d, attendu 1", n)
	}

	// Droit étendu à toutes les agences, accordé à cette personne seulement.
	a.want(200, admin, "PUT", "/v1/admin/staff/"+chief.ID.String()+"/permissions",
		map[string]any{"granted": []string{auth.PermAllAgencies}, "revoked": []string{}})
	a.want(200, chief, "PUT", path(other, "/onboard-quota"), quota)
}

func TestConfigurablePermissions(t *testing.T) {
	a := newAPI(t)
	admin, cashier, agent := a.staff(seed.AdminEmail), a.staff(seed.CashierEmail), a.staff(seed.AgentEmail)
	role := func(r string) string { return "/v1/admin/roles/" + r + "/permissions" }
	person := "/v1/admin/staff/" + cashier.ID.String() + "/permissions"
	perms := func(extra ...string) map[string]any {
		out := []string{}
		for code := range auth.EffectivePermissions(auth.RoleCashier) {
			out = append(out, code)
		}
		return map[string]any{"permissions": append(out, extra...)}
	}

	a.want(403, cashier, "GET", "/v1/admin/reviews", nil)
	a.want(200, admin, "PUT", role("cashier"), perms(auth.PermReviews))
	a.want(200, cashier, "GET", "/v1/admin/reviews", nil) // effet immédiat, même session
	me := a.want(200, cashier, "GET", "/v1/me", nil)["staff"].(map[string]any)["permissions"].([]any)
	if !slices.Contains(me, any(auth.PermReviews)) {
		t.Error("/v1/me ne renvoie pas le droit ajouté")
	}

	// Exception personnelle : l'emporte sur le rôle.
	a.want(200, admin, "PUT", person, map[string]any{"granted": []string{}, "revoked": []string{auth.PermReviews, auth.PermBookingsView}})
	a.want(403, cashier, "GET", "/v1/admin/reviews", nil)
	a.want(403, cashier, "GET", "/v1/admin/bookings", nil)
	a.want(200, admin, "PUT", person, map[string]any{"granted": []string{}, "revoked": []string{}})
	a.want(200, cashier, "GET", "/v1/admin/bookings", nil)

	// Retour aux droits d'origine : plus aucun écart enregistré.
	a.want(200, admin, "PUT", role("cashier"), perms())
	a.want(403, cashier, "GET", "/v1/admin/reviews", nil)
	if n := testdb.One[int](t, a.db, "SELECT count(*)::int FROM role_permissions"); n != 0 {
		t.Errorf("écarts enregistrés : %d, attendu 0", n)
	}

	// Garde-fous.
	a.want(403, cashier, "GET", "/v1/admin/permissions", nil)
	a.want(403, cashier, "PUT", role("cashier"), perms(auth.PermRefundsPay))
	a.want(422, admin, "PUT", role("boarding_agent"), map[string]any{"permissions": []string{auth.PermRefundsPay}})
	a.want(422, admin, "PUT", "/v1/admin/staff/"+agent.ID.String()+"/permissions",
		map[string]any{"granted": []string{auth.PermAllAgencies}, "revoked": []string{}})
	a.want(422, admin, "PUT", role("company_admin"), perms())
	a.want(422, admin, "PUT", role("cashier"), perms("inconnu"))
	a.want(422, admin, "PUT", "/v1/admin/staff/"+admin.ID.String()+"/permissions", map[string]any{"granted": []string{}, "revoked": []string{auth.PermAudit}})
	old := admin
	past := time.Now().Add(-time.Hour)
	old.MFAAt = &past
	a.want(403, old, "PUT", role("cashier"), perms())

	// Changement de rôle : les exceptions ne suivent pas.
	a.want(200, admin, "PUT", person, map[string]any{"granted": []string{auth.PermAudit}, "revoked": []string{}})
	a.want(200, admin, "PUT", "/v1/admin/staff/"+cashier.ID.String(), map[string]any{"full_name": "Caissier", "role": "parcel_agent",
		"agency_id": cashier.AgencyID, "is_active": true})
	if n := testdb.One[int](t, a.db, "SELECT count(*)::int FROM staff_permissions WHERE staff_id = $1", cashier.ID); n != 0 {
		t.Errorf("exceptions après changement de rôle : %d, attendu 0", n)
	}
	if n := testdb.One[int](t, a.db, "SELECT count(*)::int FROM audit_logs WHERE action IN ('role.permissions_updated', 'staff.permissions_updated')"); n < 4 {
		t.Errorf("journal d'audit : %d entrées", n)
	}
}

func TestLateOfflineSales(t *testing.T) {
	a := newAPI(t)
	admin, agent := a.staff(seed.AdminEmail), a.staff(seed.AgentEmail)
	device := testdb.One[uuid.UUID](t, a.db, "SELECT id FROM devices WHERE staff_id = $1", agent.ID).String()
	dep := a.departure("cotonou", 0)
	testdb.Exec(t, a.db, "UPDATE departures SET agent_id = $1 WHERE id = $2", agent.ID, dep)
	base := "/v1/agent/departures/" + dep.String()
	n := 0
	sale := func(offline bool) map[string]any {
		n++
		s := map[string]any{"client_sale_id": fmt.Sprintf("s%d", n), "boarding_seq": 0, "alighting_seq": 5,
			"passengers": []map[string]any{{"name": "Voyageur"}}, "sold_at": time.Now().Add(time.Duration(n)*time.Second - time.Hour)}
		if offline {
			s["offline"], s["collected"] = true, 5000
		}
		return s
	}
	send := func(code int, sales ...map[string]any) []any {
		t.Helper()
		l, _ := a.want(code, agent, "POST", base+"/sales", map[string]any{"sales": sales}, device)["list"].([]any)
		return l
	}
	result := func(l []any, i int) string { return l[i].(map[string]any)["result"].(string) }
	shift := func(days int) {
		testdb.Exec(t, a.db, "UPDATE departures SET departure_at = now() - make_interval(days => $1), arrival_eta = now() - make_interval(days => $1) + interval '7 hours' WHERE id = $2", days, dep)
	}

	shift(0)
	// Ventes traitées dans l'ordre de leur heure : la deuxième est impossible, les autres passent quand même.
	first, bad, last := sale(true), sale(true), sale(true)
	bad["alighting_seq"] = 90
	l := send(200, first, bad, last)
	if result(l, 0) != "recorded" || result(l, 1) != "issue" || result(l, 2) != "recorded" {
		t.Fatalf("lot : %v", l)
	}

	// Remise, puis vente arrivée cinq jours après : complément à remettre.
	handover := "/v1/admin/departures/" + dep.String() + "/onboard/handover"
	sum := a.want(200, admin, "GET", "/v1/admin/departures/"+dep.String()+"/onboard", nil)
	due := sum["remaining_cash"].(float64)
	if due != sum["cash"].(float64)+5000 {
		t.Fatalf("reste à remettre %v, ventes %v + anomalie 5000", due, sum["cash"])
	}
	body := func(v float64) map[string]any {
		return map[string]any{"counted_cash": v, "agency_id": a.staff(seed.CashierEmail).AgencyID}
	}
	if a.want(200, admin, "POST", handover, body(due))["handover"] == nil {
		t.Error("remise absente du résumé")
	}
	a.want(409, admin, "POST", handover, body(0))

	shift(5)
	send(404, sale(false)) // en direct : toujours limité à la veille et au lendemain
	late := sale(true)
	if r := result(send(200, late), 0); r != "recorded" && r != "issue" {
		t.Fatalf("vente tardive : %s", r)
	}
	send(200, late) // renvoi sans effet
	sum = a.want(200, admin, "GET", "/v1/admin/departures/"+dep.String()+"/onboard", nil)
	if sum["remaining_cash"].(float64) <= 0 || sum["handover"] != nil {
		t.Fatalf("complément attendu : %v", sum["remaining_cash"])
	}
	a.want(200, admin, "POST", handover, body(sum["remaining_cash"].(float64)))

	// Contrôleur remplacé : la vente est gardée en anomalie.
	testdb.Exec(t, a.db, "UPDATE departures SET agent_id = NULL WHERE id = $1", dep)
	if r := result(send(200, sale(true)), 0); r != "issue" {
		t.Fatalf("contrôleur remplacé : %s", r)
	}
	other := testdb.One[uuid.UUID](t, a.db, "SELECT gen_random_uuid()")
	a.want(404, agent, "POST", "/v1/agent/departures/"+other.String()+"/sales", map[string]any{"sales": []any{sale(true)}}, device)
}

// TestOnboardSellPermission : sans le droit « Vendre à bord », le contrôleur garde ses autres fonctions à bord
// et aucune vente déjà encaissée sans réseau n'est perdue.
func TestOnboardSellPermission(t *testing.T) {
	a := newAPI(t)
	admin, agent, driver := a.staff(seed.AdminEmail), a.staff(seed.AgentEmail), a.staff(seed.AgentEmail)
	device := testdb.One[uuid.UUID](t, a.db, "SELECT id FROM devices WHERE staff_id = $1", agent.ID).String()
	dep := a.departure("cotonou", 0)
	testdb.Exec(t, a.db, "UPDATE departures SET agent_id = $1, departure_at = now(), arrival_eta = now() + interval '7 hours' WHERE id = $2", agent.ID, dep)
	base := "/v1/agent/departures/" + dep.String()
	n := 0
	sale := func(offline bool) map[string]any {
		n++
		s := map[string]any{"client_sale_id": fmt.Sprintf("p%d", n), "boarding_seq": 0, "alighting_seq": 5,
			"passengers": []map[string]any{{"name": "Voyageur"}}, "sold_at": time.Now().Add(-time.Minute)}
		if offline {
			s["offline"], s["collected"] = true, 5000
		}
		return s
	}
	send := func(code int, s map[string]any) map[string]any {
		t.Helper()
		l, _ := a.want(code, agent, "POST", base+"/sales", map[string]any{"sales": []any{s}}, device)["list"].([]any)
		if len(l) == 0 {
			return nil
		}
		return l[0].(map[string]any)
	}
	manifest := func(sells bool) {
		t.Helper()
		m := a.want(200, agent, "GET", base+"/manifest", nil)
		if _, ok := m["onboard"]; ok != sells || m["controller"] != true {
			t.Errorf("manifeste : vente à bord = %v (attendu %v), contrôleur = %v", ok, sells, m["controller"])
		}
	}

	// D'origine : le contrôleur affecté vend à bord ; un chauffeur affecté comme contrôleur aussi.
	manifest(true)
	send(200, sale(false))
	driver.Role = auth.RoleDriver
	if !driver.Can(auth.PermOnboardSell) {
		t.Error("chauffeur contrôleur : vente à bord perdue")
	}

	person := "/v1/admin/staff/" + agent.ID.String() + "/permissions"
	a.want(200, admin, "PUT", person, map[string]any{"granted": []string{}, "revoked": []string{auth.PermOnboardSell}})
	manifest(false)
	send(403, sale(false))
	offline := sale(true)
	if r := send(200, offline); r["result"] != "issue" {
		t.Errorf("vente sans réseau : %v, attendu une anomalie", r)
	}
	send(200, offline) // renvoi sans effet
	if c := testdb.One[int](t, a.db, "SELECT count(*)::int FROM onboard_sale_issues WHERE departure_id = $1", dep); c != 1 {
		t.Errorf("anomalies : %d, attendu 1", c)
	}
	// Le reste de ses fonctions à bord : caisse, arrêts.
	a.want(200, agent, "GET", base+"/onboard", nil)
	a.want(200, agent, "POST", base+"/stop-events", map[string]any{"events": []map[string]any{
		{"client_id": "arret-1", "type": "arrival", "seq": 0, "at": time.Now()}}}, device)

	a.want(200, admin, "PUT", person, map[string]any{"granted": []string{}, "revoked": []string{}})
	manifest(true)
	send(200, sale(false))
}

// TestDepartureButtonAndSeatChoice : le bouton « Déclarer le départ » vaut départ du premier arrêt (journal,
// suivi et liste du voyageur), et le contrôleur choisit sur le plan les sièges qu'il vend.
func TestDepartureButtonAndSeatChoice(t *testing.T) {
	a := newAPI(t)
	agent := a.staff(seed.AgentEmail)
	device := testdb.One[uuid.UUID](t, a.db, "SELECT id FROM devices WHERE staff_id = $1", agent.ID).String()
	dep := a.departure("cotonou", 0)
	testdb.Exec(t, a.db, "UPDATE departures SET agent_id = $1, departure_at = now(), arrival_eta = now() + interval '7 hours' WHERE id = $2", agent.ID, dep)
	base := "/v1/agent/departures/" + dep.String()

	seats := func() map[string]map[string]any {
		t.Helper()
		out := map[string]map[string]any{}
		for _, c := range a.want(200, agent, "GET", base+"/seats?boarding=0&alighting=5", nil)["cells"].([]any) {
			if cell := c.(map[string]any); cell["kind"] == "seat" {
				out[cell["id"].(string)] = cell
			}
		}
		return out
	}
	a.want(200, a.staff(seed.AdminEmail), "PUT", "/v1/admin/departures/"+dep.String()+"/onboard-quota", map[string]any{"seats": 2})
	quota := testdb.One[string](t, a.db, "SELECT seat_cell_id::text FROM departure_blocked_seats WHERE departure_id = $1 AND kind = 'onboard' LIMIT 1", dep)
	free := ""
	for id, c := range seats() {
		if c["state"] == "available" && id != quota {
			free = id
		}
	}
	if s := seats()[quota]; s["state"] != "available" {
		t.Errorf("place du quota : %v, attendu libre pour le contrôleur", s["state"])
	}
	price := seats()[quota]["price"].(float64) + seats()[free]["price"].(float64)
	sale := func(id string) map[string]any {
		return map[string]any{"sales": []any{map[string]any{"client_sale_id": id, "boarding_seq": 0, "alighting_seq": 5,
			"contact_phone": "+2290197112244", "sold_at": time.Now(),
			"passengers": []map[string]any{{"name": "Awa", "seat_id": quota}, {"name": "Koffi", "seat_id": free}}}}}
	}
	r := a.want(200, agent, "POST", base+"/sales", sale("choix-1"), device)["list"].([]any)[0].(map[string]any)
	b := r["booking"].(map[string]any)
	if b["total_amount"].(float64) != price {
		t.Errorf("prix : %v, annoncé sur le plan %v", b["total_amount"], price)
	}
	for i, want := range []string{quota, free} {
		if got := b["seats"].([]any)[i].(map[string]any)["seat_id"]; got != want {
			t.Errorf("siège %d : %v, choisi %v", i, got, want)
		}
	}
	if s := seats()[free]["state"]; s != "boarded" {
		t.Errorf("siège vendu : %v sur le plan", s)
	}
	a.want(409, agent, "POST", base+"/sales", sale("choix-2"), device) // déjà pris : refusé, jamais remplacé en silence
	a.want(422, agent, "GET", base+"/seats?boarding=5&alighting=5", nil)
	stranger := agent
	stranger.ID = uuid.New()
	a.want(404, stranger, "GET", base+"/seats?boarding=0&alighting=5", nil)

	traveller := auth.Principal{Type: auth.SubjectCustomer,
		ID: testdb.One[uuid.UUID](t, a.db, "SELECT customer_id FROM bookings WHERE id = $1", b["id"])}
	state := func(want string) {
		t.Helper()
		if got := a.want(200, traveller, "GET", "/v1/bookings", nil)["list"].([]any)[0].(map[string]any)["trip_state"]; got != want {
			t.Errorf("liste des voyages : %v, attendu %s", got, want)
		}
	}
	visits := func() []any {
		t.Helper()
		return a.want(200, traveller, "GET", "/v1/bookings/"+b["id"].(string)+"/trip", nil)["visits"].([]any)
	}
	event := func(id string, e map[string]any) {
		t.Helper()
		e["client_id"], e["at"] = id, time.Now()
		a.want(200, agent, "POST", base+"/stop-events", map[string]any{"events": []any{e}}, device)
	}
	state("scheduled")
	a.want(200, agent, "POST", base+"/status", map[string]any{"status": "boarding"})
	state("boarding")
	a.want(200, agent, "POST", base+"/status", map[string]any{"status": "departed"})
	state("en_route")
	if v := visits(); len(v) != 1 || v[0].(map[string]any)["departed_at"] == nil {
		t.Errorf("journal après « Déclarer le départ » : %v", v)
	}
	event("i1", map[string]any{"type": "arrival", "reason": "police"})
	state("stopped")
	event("i2", map[string]any{"type": "departure"})
	state("en_route")
	// Personne à l'arrêt 1 ni 2 : le car va droit à l'arrêt 3. Les arrêts dépassés ne sont plus en vente.
	event("i3", map[string]any{"type": "arrival", "seq": 3})
	event("i4", map[string]any{"type": "departure"})
	for seq, want := range map[int]bool{1: true, 2: true, 3: true, 4: false} {
		if err := a.db.Tx(context.Background(), database.System(), func(_ pgx.Tx, q *store.Queries) error {
			if gone, err := segment.Departed(context.Background(), q, dep, seq); err != nil || gone != want {
				t.Errorf("arrêt %d dépassé : %v (%v), attendu %v", seq, gone, err, want)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	a.want(200, agent, "POST", base+"/status", map[string]any{"status": "arrived"})
	state("arrived")
	if v := visits(); len(v) != 4 {
		t.Errorf("journal à l'arrivée : %d arrêts, attendu 4", len(v))
	}
}

// TestTravellerSeesStops : un voyageur (ici monté en route, reconnu par son téléphone) voit chaque arrêt et
// chaque départ dès que le contrôleur les déclare ; un autre client ne voit rien.
func TestTravellerSeesStops(t *testing.T) {
	a := newAPI(t)
	agent := a.staff(seed.AgentEmail)
	device := testdb.One[uuid.UUID](t, a.db, "SELECT id FROM devices WHERE staff_id = $1", agent.ID).String()
	dep := a.departure("cotonou", 0)
	testdb.Exec(t, a.db, "UPDATE departures SET agent_id = $1, departure_at = now(), arrival_eta = now() + interval '7 hours' WHERE id = $2", agent.ID, dep)
	base := "/v1/agent/departures/" + dep.String()
	a.want(200, agent, "POST", base+"/sales", map[string]any{"sales": []any{map[string]any{"client_sale_id": "suivi", "boarding_seq": 0,
		"alighting_seq": 5, "contact_phone": "+2290197112233", "passengers": []map[string]any{{"name": "Voyageur"}}, "sold_at": time.Now()}}}, device)
	booking := testdb.One[uuid.UUID](t, a.db, "SELECT id FROM bookings WHERE departure_id = $1 AND contact_phone = '+2290197112233'", dep)
	traveller := auth.Principal{Type: auth.SubjectCustomer,
		ID: testdb.One[uuid.UUID](t, a.db, "SELECT customer_id FROM bookings WHERE id = $1", booking)}
	trip := "/v1/bookings/" + booking.String() + "/trip"

	start := time.Now().Add(-time.Hour)
	for i, e := range []map[string]any{
		{"type": "arrival", "seq": 0},
		{"type": "departure"},
		{"type": "arrival", "reason": "police"},
		{"type": "departure"},
	} {
		e["client_id"], e["at"] = fmt.Sprintf("e%d", i), start.Add(time.Duration(i)*time.Minute)
		a.want(200, agent, "POST", base+"/stop-events", map[string]any{"events": []any{e}}, device)
		visits := a.want(200, traveller, "GET", trip, nil)["visits"].([]any)
		if len(visits) != i/2+1 {
			t.Fatalf("événement %d : %d arrêts visibles, attendu %d", i, len(visits), i/2+1)
		}
		last := visits[len(visits)-1].(map[string]any)
		if _, left := last["departed_at"]; left != (i%2 == 1) {
			t.Errorf("événement %d : reparti = %v", i, left)
		}
	}
	a.want(404, auth.Principal{Type: auth.SubjectCustomer, ID: uuid.New()}, "GET", trip, nil)
}

// TestTripFeedback : lien public sans donnée personnelle, notifications à bord, avis sur le chauffeur et le contrôleur.
func TestTripFeedback(t *testing.T) {
	a := newAPI(t)
	admin, agent := a.staff(seed.AdminEmail), a.staff(seed.AgentEmail)
	driver := a.hire("chauffeur@test.local", auth.RoleDriver, "cotonou")
	device := testdb.One[uuid.UUID](t, a.db, "SELECT id FROM devices WHERE staff_id = $1", agent.ID).String()
	dep := a.departure("cotonou", 0)
	testdb.Exec(t, a.db, `UPDATE departures SET agent_id = $1, driver_id = $2, departure_at = now(),
		arrival_eta = now() + interval '7 hours' WHERE id = $3`, agent.ID, driver.ID, dep)
	base := "/v1/agent/departures/" + dep.String()
	last := testdb.One[int](t, a.db, "SELECT max(seq)::int FROM departure_stops WHERE departure_id = $1", dep)

	// Deux voyageurs à bord : l'un descend à l'arrêt 2, l'autre au terminus.
	sell := func(phone string, alighting int) (auth.Principal, uuid.UUID) {
		t.Helper()
		a.want(200, agent, "POST", base+"/sales", map[string]any{"sales": []any{map[string]any{"client_sale_id": phone, "boarding_seq": 0,
			"alighting_seq": alighting, "contact_phone": phone, "passengers": []map[string]any{{"name": "Awa Secret"}}, "sold_at": time.Now()}}}, device)
		id := testdb.One[uuid.UUID](t, a.db, "SELECT id FROM bookings WHERE departure_id = $1 AND contact_phone = $2", dep, phone)
		return auth.Principal{Type: auth.SubjectCustomer, ID: testdb.One[uuid.UUID](t, a.db, "SELECT customer_id FROM bookings WHERE id = $1", id)}, id
	}
	near, nearBooking := sell("+2290197000001", 2)
	far, farBooking := sell("+2290197000002", last)
	n := 0
	event := func(e map[string]any) {
		t.Helper()
		n++
		e["client_id"], e["at"] = fmt.Sprintf("f%d", n), time.Now()
		a.want(200, agent, "POST", base+"/stop-events", map[string]any{"events": []any{e}}, device)
	}
	notes := func(p auth.Principal, kind string) int {
		return testdb.One[int](t, a.db, "SELECT count(*)::int FROM inbox_messages WHERE customer_id = $1 AND kind = $2", p.ID, kind)
	}
	notifier := &notify.Notifier{DB: a.db}
	unplanned := func() {
		t.Helper()
		id := testdb.One[uuid.UUID](t, a.db, "SELECT id FROM departure_stop_visits WHERE departure_id = $1 AND seq IS NULL ORDER BY arrived_at DESC LIMIT 1", dep)
		if err := (&notify.UnplannedStopWorker{N: notifier}).Work(context.Background(),
			&river.Job[jobs.UnplannedStopArgs]{Args: jobs.UnplannedStopArgs{DepartureID: dep, VisitID: id}}); err != nil {
			t.Fatal(err)
		}
	}

	review := func(id uuid.UUID) string { return "/v1/bookings/" + id.String() + "/review" }
	event(map[string]any{"type": "arrival", "seq": 0})
	event(map[string]any{"type": "departure"})
	event(map[string]any{"type": "arrival", "reason": "police", "note": "Papiers de Koffi"})
	unplanned()
	unplanned() // une seule fois par personne
	if notes(near, "unplanned_stop") != 1 || notes(far, "unplanned_stop") != 1 {
		t.Errorf("arrêt imprévu : %d et %d notifications", notes(near, "unplanned_stop"), notes(far, "unplanned_stop"))
	}
	event(map[string]any{"type": "departure"})
	// Pause : annoncée. Descente d'un voyageur en route : visible dans le suivi, sans notification.
	event(map[string]any{"type": "arrival", "reason": "pause", "note": "15 min environ"})
	unplanned()
	event(map[string]any{"type": "departure"})
	if n := testdb.One[int](t, a.db, "SELECT count(*)::int FROM inbox_messages WHERE customer_id = $1 AND title = 'Pause en cours de route'", near.ID); n != 1 {
		t.Errorf("pause : %d notifications", n)
	}
	event(map[string]any{"type": "arrival", "reason": "dropoff", "note": "Carrefour Kilibo"})
	unplanned()
	event(map[string]any{"type": "departure"})
	if notes(near, "unplanned_stop") != 1 || notes(near, "trip_pause") != 1 {
		t.Errorf("descente d'un voyageur : %d et %d notifications, attendu 1 et 1", notes(near, "unplanned_stop"), notes(near, "trip_pause"))
	}

	// Rappel de départ : 5 min avant l'heure annoncée ; annulé si l'heure est décalée ou si le car est reparti.
	event(map[string]any{"type": "arrival", "reason": "pause", "leave_in_minutes": 15})
	remind := func(controller bool) {
		t.Helper()
		var args jobs.LeavingSoonArgs
		args.DepartureID, args.Controller = dep, controller
		args.VisitID = testdb.One[uuid.UUID](t, a.db, "SELECT id FROM departure_stop_visits WHERE departure_id = $1 ORDER BY arrived_at DESC LIMIT 1", dep)
		args.PlannedAt = testdb.One[time.Time](t, a.db, "SELECT planned_departure_at FROM departure_stop_visits WHERE id = $1", args.VisitID)
		stale := args
		stale.PlannedAt = args.PlannedAt.Add(-time.Minute)
		for _, x := range []jobs.LeavingSoonArgs{stale, args, args} {
			if err := (&notify.LeavingSoonWorker{N: notifier}).Work(context.Background(), &river.Job[jobs.LeavingSoonArgs]{Args: x}); err != nil {
				t.Fatal(err)
			}
		}
	}
	jobsAt := func() (n int, minutes int) {
		return testdb.One[int](t, a.db, "SELECT count(*)::int FROM river_job WHERE kind = 'notify_leaving_soon'"),
			testdb.One[int](t, a.db, `SELECT round(extract(epoch FROM scheduled_at - now()) / 60)::int FROM river_job
				WHERE kind = 'notify_leaving_soon' ORDER BY id DESC LIMIT 1`)
	}
	if c, m := jobsAt(); c != 1 || m != 10 {
		t.Errorf("pause de 15 min : %d rappel(s), dans %d min ; attendu 1, dans 10 min", c, m)
	}
	remind(true)
	staff := testdb.One[int](t, a.db, "SELECT count(*)::int FROM inbox_messages WHERE staff_id = $1 AND kind = 'departure_soon'", agent.ID)
	if notes(near, "departure_soon") != 1 || notes(far, "departure_soon") != 1 || staff != 1 {
		t.Errorf("rappel : %d, %d et contrôleur %d ; attendu 1 chacun", notes(near, "departure_soon"), notes(far, "departure_soon"), staff)
	}
	event(map[string]any{"type": "leave_in", "leave_in_minutes": 5}) // « On repart dans 5 min »
	if c, m := jobsAt(); c != 2 || m > 0 {
		t.Errorf("annonce : %d rappel(s), dans %d min ; attendu 2, tout de suite", c, m)
	}
	remind(false)
	if notes(near, "departure_soon") != 2 {
		t.Errorf("annonce du contrôleur : %d notifications, attendu 2", notes(near, "departure_soon"))
	}
	event(map[string]any{"type": "departure"})
	remind(true)
	if notes(near, "departure_soon") != 2 {
		t.Error("rappel envoyé alors que le car est reparti")
	}
	event(map[string]any{"type": "arrival", "reason": "pause", "leave_in_minutes": 5}) // trop court : pas de rappel
	if c, _ := jobsAt(); c != 2 {
		t.Errorf("pause de 5 min : %d rappels, attendu 2", c)
	}
	event(map[string]any{"type": "departure"})
	event(map[string]any{"type": "arrival", "seq": 1})
	event(map[string]any{"type": "departure"})
	// Arrêt 2 (descente du voyageur) : annoncé dès qu'aucun arrêt n'est desservi avant lui.
	progress := func(seq int) {
		t.Helper()
		if err := (&notify.DepartureProgressWorker{N: notifier}).Work(context.Background(), &river.Job[jobs.DepartureProgressArgs]{
			Args: jobs.DepartureProgressArgs{DepartureID: dep, Seq: seq, DepartedAt: time.Now()}}); err != nil {
			t.Fatal(err)
		}
	}
	progress(1)
	if notes(near, "arrival_soon") != 1 || notes(far, "arrival_soon") != 0 {
		t.Errorf("prochaine descente : %d et %d notifications", notes(near, "arrival_soon"), notes(far, "arrival_soon"))
	}

	// Lien public : avancement seulement.
	share := a.want(200, near, "GET", "/v1/bookings/"+nearBooking.String()+"/trip", nil)["share_url"].(string)
	token := share[strings.LastIndex(share, "/")+1:]
	if m := a.want(200, agent, "GET", base+"/manifest", nil)["track_url"]; m != share {
		t.Errorf("lien du contrôleur %v, du voyageur %v", m, share)
	}
	public := a.want(200, auth.Principal{}, "GET", "/v1/public/trips/"+token, nil)
	raw, _ := json.Marshal(public)
	if len(public["visits"].([]any)) != 7 {
		t.Errorf("arrêts publics : %s", raw)
	}
	for _, place := range []string{"15 min environ", "Carrefour Kilibo"} {
		if !strings.Contains(string(raw), place) {
			t.Errorf("le lien public n'indique pas « %s »", place)
		}
	}
	for _, private := range []string{"Awa", "Koffi", "+229", agent.ID.String(), driver.ID.String()} {
		if strings.Contains(string(raw), private) {
			t.Errorf("le lien public révèle %q", private)
		}
	}
	a.want(404, auth.Principal{}, "GET", "/v1/public/trips/"+strings.Repeat("0", 32), nil)

	// Avis : possible seulement une fois son arrêt de descente atteint, une seule fois, par le voyageur lui-même.
	input := map[string]any{"rating": 5, "driver": 2, "controller": 4, "crew_comment": "Conduite trop rapide", "publish_consent": true}
	a.want(409, near, "POST", review(nearBooking), input)
	event(map[string]any{"type": "arrival", "seq": 2})
	// Arrêts suivants sans voyageur : traversés, le prochain arrêt annoncé est le terminus.
	progress(2)
	if notes(far, "arrival_soon") != 1 {
		t.Errorf("terminus après des arrêts sans voyageur : %d notifications", notes(far, "arrival_soon"))
	}
	if a.want(200, far, "GET", review(farBooking), nil)["allowed"] != false {
		t.Error("avis ouvert avant l'arrivée")
	}
	if st := a.want(200, near, "GET", review(nearBooking), nil); st["allowed"] != true || st["has_driver"] != true || st["has_controller"] != true {
		t.Errorf("avis : %v", st)
	}
	a.want(404, far, "POST", review(nearBooking), input)
	a.want(204, near, "POST", review(nearBooking), input)
	a.want(409, near, "POST", review(nearBooking), input)

	list := a.want(200, admin, "GET", "/v1/admin/reviews", nil)
	rv := list["reviews"].([]any)[0].(map[string]any)
	if rv["driver"] != 2.0 || rv["driver_name"] == "" || rv["incident_reference"] == nil || rv["crew_comment"] != "Conduite trop rapide" {
		t.Errorf("avis reçu : %v", rv)
	}
	crew := list["crew"].([]any)
	if len(crew) != 2 || crew[0].(map[string]any)["staff_id"] != driver.ID.String() || crew[0].(map[string]any)["negative"] != 1.0 {
		t.Errorf("notes de l'équipage : %v", crew)
	}
	testdb.Exec(t, a.db, `UPDATE departures SET status = 'arrived', departure_at = now() - interval '32 hours',
		arrival_eta = now() - interval '25 hours' WHERE id = $1`, dep)
	a.want(410, auth.Principal{}, "GET", "/v1/public/trips/"+token, nil)
}

// TestBookFromVillage : un voyageur réserve au départ d'un village sans agence, sur la route ; le car vient l'y
// prendre et le contrôleur le voit attendu à cet arrêt.
func TestBookFromVillage(t *testing.T) {
	a := newAPI(t)
	admin, agent := a.staff(seed.AdminEmail), a.staff(seed.AgentEmail)
	agencyStop := func(slug string) string {
		return testdb.One[string](t, a.db, `SELECT sp.id::text FROM stop_points sp JOIN cities c ON c.id = sp.city_id
			WHERE c.slug = $1 AND sp.agency_id IS NOT NULL ORDER BY sp.name LIMIT 1`, slug)
	}
	kilibo := a.want(200, admin, "POST", "/v1/admin/cities", map[string]any{"name": "Kilibo"})
	stop := a.want(200, admin, "POST", "/v1/admin/stop-points", map[string]any{"city_id": kilibo["id"], "name": "Carrefour Kilibo",
		"address": "", "is_active": true})
	route := a.want(200, admin, "POST", "/v1/admin/routes", map[string]any{"name": "Cotonou → Natitingou (villages)", "base_price": 10000,
		"pricing_mode": "grid", "included_baggage_kg": 20, "is_active": true,
		"fares": []any{map[string]any{"from_city_id": kilibo["id"], "price": 4000,
			"to_city_id": testdb.One[string](t, a.db, "SELECT id::text FROM cities WHERE slug = 'natitingou'")}},
		"stops": []any{
			map[string]any{"stop_point_id": agencyStop("cotonou"), "offset_minutes": 0, "can_board": true, "can_alight": false},
			map[string]any{"stop_point_id": agencyStop("bohicon"), "offset_minutes": 150, "pause_minutes": 15, "can_board": true, "can_alight": true},
			map[string]any{"stop_point_id": stop["id"], "offset_minutes": 330, "can_board": true, "can_alight": true},
			map[string]any{"stop_point_id": agencyStop("natitingou"), "offset_minutes": 600, "can_board": false, "can_alight": true}}})
	at := time.Now().AddDate(0, 0, 20).Truncate(24 * time.Hour).Add(6 * time.Hour)
	testdb.Exec(t, a.db, "DELETE FROM departures d WHERE d.departure_at::date = $1::date AND NOT EXISTS (SELECT 1 FROM bookings b WHERE b.departure_id = d.id)", at)
	dep := a.want(201, admin, "POST", "/v1/admin/departures", map[string]any{"route_id": route["id"], "departure_at": at, "agent_id": agent.ID,
		"bus_id": testdb.One[string](t, a.db, "SELECT id::text FROM buses ORDER BY plate_number LIMIT 1")})

	found := a.want(200, auth.Principal{}, "GET", "/v1/public/departures/search?from=kilibo&to=natitingou&date="+at.Format(time.DateOnly), nil)["list"].([]any)
	if len(found) != 1 {
		t.Fatalf("Kilibo → Natitingou : %d départs, attendu 1", len(found))
	}
	r := found[0].(map[string]any)
	if r["boarding_seq"] != 2.0 || r["base_price"] != 4000.0 || r["origin_agency_name"] != "Carrefour Kilibo" {
		t.Errorf("recherche : %v", r)
	}
	traveller := auth.Principal{Type: auth.SubjectCustomer, ID: testdb.One[uuid.UUID](t, a.db,
		"INSERT INTO customers (phone, full_name, referral_code) VALUES ('+2290197112255', 'Awa Kilibo', 'KILIBO1') RETURNING id")}
	code, b := a.call(traveller, "POST", "/v1/bookings", map[string]any{"departure_id": r["id"], "boarding_seq": 2, "alighting_seq": 3,
		"contact_name": "Awa Kilibo", "contact_phone": "+2290197112255", "passengers": []any{map[string]any{"name": "Awa Kilibo"}}})
	if code >= 300 {
		t.Fatalf("réservation : %d %v", code, b)
	}
	id := testdb.One[string](t, a.db, "SELECT id::text FROM bookings WHERE contact_phone = '+2290197112255'")
	a.want(200, admin, "POST", "/v1/admin/bookings/"+id+"/collect", map[string]any{"method": "cash",
		"agency_id": testdb.One[string](t, a.db, "SELECT agency_id::text FROM stop_points WHERE id = $1", agencyStop("cotonou"))})

	testdb.Exec(t, a.db, "UPDATE departures SET departure_at = now(), arrival_eta = now() + interval '10 hours' WHERE id = $1", dep["id"])
	list := a.want(200, agent, "GET", "/v1/agent/departures/"+dep["id"].(string)+"/manifest", nil)["passengers"].([]any)
	if len(list) != 1 || list[0].(map[string]any)["boarding_seq"] != 2.0 {
		t.Errorf("liste du contrôleur : %v", list)
	}
}
