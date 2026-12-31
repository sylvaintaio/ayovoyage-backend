package auth

import (
	"slices"

	"github.com/google/uuid"
)

// Droits du personnel. Chaque droit a des rôles par défaut (les droits d'origine) ; la compagnie peut
// en accorder ou en retirer à un rôle ou à une personne. L'administrateur garde toujours tous les droits,
// et la gestion des comptes, des droits et des paramètres de la compagnie lui reste réservée.
const (
	PermDashboard        = "dashboard.view"
	PermBookingsView     = "bookings.view"
	PermBookingsSell     = "bookings.sell"
	PermOnboardSell      = "onboard.sell"
	PermBookingsCancel   = "bookings.cancel"
	PermPayLaterUnblock  = "bookings.unblock"
	PermDeparturesManage = "departures.manage"
	PermDeparturesCancel = "departures.cancel"
	PermAllAgencies      = "agencies.all"
	PermAgencyUpdate     = "agencies.update"
	PermCashView         = "cash.view"
	PermCashManage       = "cash.manage"
	PermRefundsDecide    = "refunds.decide"
	PermRefundsHigh      = "refunds.approve_high"
	PermRefundsPay       = "refunds.pay"
	PermInvoicesView     = "invoices.view"
	PermInvoicesExport   = "invoices.export"
	PermParcelsDesk      = "parcels.desk"
	PermParcelsHandle    = "parcels.handle"
	PermParcelsCancel    = "parcels.cancel"
	PermParcelsReturn    = "parcels.return"
	PermParcelsTariffs   = "parcels.tariffs"
	PermIncidents        = "incidents.manage"
	PermBaggage          = "baggage.manage"
	PermNetwork          = "network.manage"
	PermRoutes           = "routes.manage"
	PermFleet            = "fleet.manage"
	PermReviews          = "reviews.moderate"
	PermPromosView       = "promos.view"
	PermPromosManage     = "promos.manage"
	PermLoyaltyView      = "loyalty.view"
	PermLoyaltyManage    = "loyalty.manage"
	PermStaffView        = "staff.view"
	PermDevices          = "devices.manage"
	PermAudit            = "audit.view"
)

// Permission décrit un droit réglable.
type Permission struct {
	Code        string
	Group       string
	Label       string
	Description string
	// Sensitive : argent, tarifs, accès étendus. Jamais accordé aux rôles de l'application Agent,
	// qui n'ont pas de double authentification.
	Sensitive bool
	// Defaults : rôles qui ont ce droit d'origine.
	Defaults []string
}

var (
	rolesAdmin    = []string{RoleCompanyAdmin}
	rolesManagers = []string{RoleCompanyAdmin, RoleAgencyManager}
	rolesDesk     = []string{RoleCompanyAdmin, RoleAgencyManager, RoleCashier}
	rolesFinance  = []string{RoleCompanyAdmin, RoleFinance}
	rolesControl  = []string{RoleCompanyAdmin, RoleAgencyManager, RoleFinance}
	rolesParcel   = []string{RoleCompanyAdmin, RoleAgencyManager, RoleCashier, RoleParcelAgent}
)

// Permissions : catalogue, dans l'ordre d'affichage.
var Permissions = []Permission{
	{PermDashboard, "Exploitation", "Tableau de bord", "Chiffre d'affaires, billets vendus, remplissage.", false, rolesControl},
	{PermBookingsView, "Exploitation", "Voir les réservations", "Rechercher une réservation, avec le téléphone du voyageur.", false,
		[]string{RoleCompanyAdmin, RoleAgencyManager, RoleCashier, RoleFinance}},
	{PermBookingsSell, "Exploitation", "Vendre et encaisser au guichet", "Vente, encaissement, modification et impression de billets.", false, rolesDesk},
	// Chauffeur compris : il peut être affecté comme contrôleur d'un départ.
	{PermOnboardSell, "Exploitation", "Vendre à bord", "Seulement sur les départs où la personne est le contrôleur, depuis son téléphone enregistré.", false,
		[]string{RoleCompanyAdmin, RoleBoardingAgent, RoleDriver}},
	{PermBookingsCancel, "Exploitation", "Annuler une réservation", "Avec ou sans frais, dans son périmètre d'agence.", false, rolesManagers},
	{PermPayLaterUnblock, "Exploitation", "Rétablir le paiement en agence", "Rendre l'option à un numéro mis à l'écart.", false, rolesManagers},
	{PermDeparturesManage, "Exploitation", "Programmer et modifier les départs", "Départs, horaires réguliers, sièges bloqués, places à bord.", false, rolesManagers},
	{PermDeparturesCancel, "Exploitation", "Annuler un départ", "Annule toutes ses réservations et crée les remboursements.", false, rolesManagers},
	{PermAllAgencies, "Exploitation", "Agir sur toutes les agences", "Sans ce droit : uniquement les départs, réservations et caisses de son agence.", true, rolesFinance},

	{PermCashView, "Argent", "Voir la caisse", "Caisse du jour, ventes à bord, historique des clôtures.", false,
		[]string{RoleCompanyAdmin, RoleAgencyManager, RoleCashier, RoleFinance}},
	{PermCashManage, "Argent", "Clôturer et recevoir la caisse", "Clôture de la journée, réception de la caisse du contrôleur.", false, rolesDesk},
	{PermRefundsDecide, "Argent", "Décider des remboursements", "Approuver ou refuser, jusqu'au seuil de la compagnie.", true, rolesControl},
	{PermRefundsHigh, "Argent", "Approuver au-delà du seuil", "Remboursements supérieurs au seuil de la compagnie.", true, rolesFinance},
	{PermRefundsPay, "Argent", "Verser les remboursements", "Marquer un remboursement comme versé.", true, rolesFinance},
	{PermInvoicesView, "Argent", "Voir les factures", "Consulter, imprimer et envoyer les factures.", false,
		[]string{RoleCompanyAdmin, RoleFinance, RoleAgencyManager, RoleCashier, RoleParcelAgent}},
	{PermInvoicesExport, "Argent", "Exporter les factures", "Export CSV pour la comptabilité.", false, rolesFinance},

	{PermParcelsDesk, "Colis et bagages", "Guichet colis", "Enregistrer, affecter et remettre un colis.", false, rolesParcel},
	{PermParcelsHandle, "Colis et bagages", "Consulter et scanner les colis", "Recherche, chargement, réception, étiquettes.", false,
		[]string{RoleCompanyAdmin, RoleAgencyManager, RoleCashier, RoleParcelAgent, RoleBoardingAgent, RoleDriver}},
	{PermParcelsCancel, "Colis et bagages", "Annuler un envoi", "Envoi non encore parti.", false, rolesManagers},
	{PermParcelsReturn, "Colis et bagages", "Rendre un colis à l'expéditeur", "", false, []string{RoleCompanyAdmin, RoleAgencyManager, RoleParcelAgent}},
	{PermParcelsTariffs, "Colis et bagages", "Modifier les tarifs colis", "", true, rolesAdmin},
	{PermIncidents, "Colis et bagages", "Traiter les réclamations", "", false, rolesParcel},
	{PermBaggage, "Colis et bagages", "Gérer les bagages en soute", "", false,
		[]string{RoleCompanyAdmin, RoleAgencyManager, RoleCashier, RoleBoardingAgent, RoleDriver}},

	{PermAgencyUpdate, "Réseau et flotte", "Modifier la fiche de son agence", "Adresse, horaires, contacts.", false, rolesManagers},
	{PermNetwork, "Réseau et flotte", "Gérer villes, agences et points d'arrêt", "", false, rolesAdmin},
	{PermRoutes, "Réseau et flotte", "Gérer les lignes et leurs tarifs", "", true, rolesAdmin},
	{PermFleet, "Réseau et flotte", "Gérer les bus et plans de sièges", "", false, rolesAdmin},

	{PermReviews, "Clients", "Modérer les avis", "Publier, masquer, répondre.", false, rolesManagers},
	{PermPromosView, "Clients", "Voir les promotions", "", false, rolesControl},
	{PermPromosManage, "Clients", "Gérer les promotions", "Codes promo et tarifs « réservez tôt ».", true, rolesAdmin},
	{PermLoyaltyView, "Clients", "Voir la fidélité", "Statistiques du programme.", false, rolesFinance},
	{PermLoyaltyManage, "Clients", "Gérer la fidélité", "Barème, niveaux, ajustement des points.", true, rolesAdmin},

	{PermStaffView, "Administration", "Voir le personnel", "Sans pouvoir modifier les comptes.", false, rolesManagers},
	{PermDevices, "Administration", "Gérer les terminaux", "Enregistrer ou désactiver un téléphone d'agent.", true, rolesManagers},
	{PermAudit, "Administration", "Consulter le journal d'audit", "", true, rolesFinance},
}

// OpAccess : droit exigé par une opération de l'API. AlsoRoles : rôles toujours admis,
// parce que l'opération sert aussi à l'application Agent ou à la finance.
type OpAccess struct {
	Perm      string
	AlsoRoles []string
}

// Operations relie les opérations (operationId) aux droits. Une opération absente garde ses rôles fixes :
// comptes, droits et paramètres (administrateur), application Agent (équipage du départ).
var Operations = opTable(map[string][]string{
	PermDashboard:    {"get-dashboard"},
	PermBookingsView: {"list-bookings"},
	PermBookingsSell: {"create-counter-booking", "collect-booking", "get-booking-policy", "list-booking-change-departures",
		"quote-booking-change-counter", "change-booking-counter", "get-ticket-pdf-staff"},
	PermBookingsCancel:  {"cancel-booking"},
	PermPayLaterUnblock: {"lift-pay-later-block"},
	PermDeparturesManage: {"create-departure", "create-recurring-departures", "update-departure", "change-departure-status",
		"block-departure-seat", "unblock-departure-seat", "set-onboard-quota", "resolve-onboard-issue",
		"create-departure-schedule", "update-departure-schedule", "delete-departure-schedule"},
	PermCashView:       {"get-cash-summary", "list-cash-closures", "get-departure-onboard"},
	PermCashManage:     {"close-cash", "hand-over-onboard-cash"},
	PermRefundsDecide:  {"list-refunds", "decide-refund"},
	PermRefundsPay:     {"mark-refund-processed"},
	PermInvoicesView:   {"list-invoices", "get-invoice", "get-invoice-pdf", "list-booking-invoices", "list-parcel-invoices", "email-invoice"},
	PermInvoicesExport: {"export-invoices"},
	PermParcelsDesk: {"quote-parcel", "create-parcel", "list-parcel-departure-options", "assign-parcel", "unassign-parcel",
		"resend-parcel-code", "deliver-parcel"},
	PermParcelsHandle:  {"list-parcels", "get-parcel", "find-parcel", "scan-parcel", "list-departure-parcels", "get-parcel-label"},
	PermParcelsCancel:  {"cancel-parcel"},
	PermParcelsReturn:  {"return-parcel"},
	PermParcelsTariffs: {"update-parcel-tariffs"},
	PermIncidents:      {"list-incidents", "get-incident", "create-incident", "update-incident", "comment-incident", "get-attachment"},
	PermBaggage:        {"check-baggage", "list-booking-baggage", "list-departure-baggage", "scan-baggage", "get-baggage-label"},
	PermAgencyUpdate:   {"update-agency"},
	PermNetwork:        {"create-city", "create-agency", "create-stop-point", "update-stop-point"},
	PermRoutes:         {"create-route", "update-route"},
	PermFleet: {"create-seat-category", "update-seat-category", "create-seat-layout", "update-seat-layout", "create-bus",
		"update-bus"},
	PermReviews:       {"list-reviews", "moderate-review"},
	PermPromosView:    {"list-promo-codes", "get-promo-code-stats", "export-promo-codes", "list-pricing-rules"},
	PermPromosManage:  {"create-promo-code", "create-promo-batch", "update-promo-code", "create-pricing-rule", "update-pricing-rule"},
	PermLoyaltyView:   {"get-loyalty-stats"},
	PermLoyaltyManage: {"update-loyalty-program", "adjust-loyalty-points"},
	PermStaffView:     {"list-staff"},
	PermDevices:       {"list-devices", "register-device", "set-device-active"},
	PermAudit:         {"list-audit-logs"},
}, map[string]OpAccess{
	"create-staff-payment": {PermBookingsSell, []string{RoleBoardingAgent}},
	"get-staff-payment":    {PermBookingsSell, []string{RoleBoardingAgent, RoleFinance}},
})

func opTable(simple map[string][]string, extra map[string]OpAccess) map[string]OpAccess {
	for perm, ops := range simple {
		for _, op := range ops {
			extra[op] = OpAccess{Perm: perm}
		}
	}
	return extra
}

// PermissionByCode renvoie un droit du catalogue.
func PermissionByCode(code string) (Permission, bool) {
	i := slices.IndexFunc(Permissions, func(p Permission) bool { return p.Code == code })
	if i < 0 {
		return Permission{}, false
	}
	return Permissions[i], true
}

// Grantable : ce droit peut-il être accordé à ce rôle ?
func Grantable(role string, p Permission) bool {
	return role == RoleCompanyAdmin || !p.Sensitive || !MFAExempt(role)
}

// Override : écart avec les droits par défaut.
type Override struct {
	Permission string
	Allowed    bool
}

// EffectivePermissions applique les écarts, dans l'ordre (rôle puis personne), aux droits par défaut du rôle.
func EffectivePermissions(role string, overrides ...Override) map[string]bool {
	out := map[string]bool{}
	for _, p := range Permissions {
		if slices.Contains(p.Defaults, role) {
			out[p.Code] = true
		}
	}
	if role == RoleCompanyAdmin {
		for _, p := range Permissions {
			out[p.Code] = true
		}
		return out
	}
	for _, o := range overrides {
		p, ok := PermissionByCode(o.Permission)
		if ok && (!o.Allowed || Grantable(role, p)) {
			out[o.Permission] = o.Allowed
		}
	}
	return out
}

// Can : le membre du personnel a-t-il ce droit ? Droits non chargés : ceux du rôle par défaut.
func (p Principal) Can(perm string) bool {
	if !p.IsStaff() {
		return false
	}
	if p.Perms == nil {
		return EffectivePermissions(p.Role)[perm]
	}
	return p.Perms[perm]
}

// CanCall : l'opération est-elle permise ? ok = false si elle n'est pas reliée à un droit.
func (p Principal) CanCall(operationID string) (allowed, ok bool) {
	a, ok := Operations[operationID]
	if !ok {
		return false, false
	}
	return p.Can(a.Perm) || p.HasRole(a.AlsoRoles...), true
}

// CanUseAgency : peut agir pour cette agence (la sienne, ou toutes avec le droit correspondant).
func (p Principal) CanUseAgency(id uuid.UUID) bool {
	return p.Can(PermAllAgencies) || (p.IsStaff() && p.AgencyID != nil && *p.AgencyID == id)
}
