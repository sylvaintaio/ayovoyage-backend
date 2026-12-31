// Package review gère les avis des voyageurs : invitation après le voyage
// (lien personnel, sans connexion), dépôt de l'avis, modération et réponse
// de la compagnie, affichage des avis publiés sur le site.
//
// Une note de 2 ou moins (globale, chauffeur ou contrôleur) ouvre automatiquement une réclamation.
package review

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"busvoyage/internal/auth"
	"busvoyage/internal/platform/apix"
	"busvoyage/internal/platform/database"
	"busvoyage/internal/platform/refgen"
	"busvoyage/internal/store"
)

const (
	tag = "Avis"
	// InvitationValidity : délai pour donner son avis après l'invitation.
	InvitationValidity = 14 * 24 * time.Hour
	// incidentThreshold : note qui déclenche une réclamation.
	incidentThreshold = 2
)

var moderators = []string{auth.RoleCompanyAdmin, auth.RoleAgencyManager}

// NewToken : jeton d'invitation (envoyé au client) et son empreinte (stockée).
func NewToken() (token string, hash []byte) {
	b := make([]byte, 24)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	token = base64.RawURLEncoding.EncodeToString(b)
	return token, HashToken(token)
}

func HashToken(token string) []byte {
	sum := sha256.Sum256([]byte(token))
	return sum[:]
}

type Handler struct {
	DB *database.DB
}

// ---------------------------------------------------------------- DTO

type Invitation struct {
	CompanyName   string    `json:"company_name"`
	Origin        string    `json:"origin_city"`
	Destination   string    `json:"destination_city"`
	DepartureAt   time.Time `json:"departure_at"`
	Reference     string    `json:"reference"`
	FirstName     string    `json:"first_name"`
	Reviewed      bool      `json:"reviewed" doc:"Avis déjà donné"`
	Expired       bool      `json:"expired"`
	HasDriver     bool      `json:"has_driver" doc:"Le chauffeur peut être noté"`
	HasController bool      `json:"has_controller" doc:"Le contrôleur peut être noté"`
}

// BookingReview : le voyageur peut-il noter ce voyage depuis son compte ?
type BookingReview struct {
	Allowed       bool   `json:"allowed" doc:"Voyage fait (arrêt de descente atteint), depuis moins de 14 jours, pas encore noté"`
	Reviewed      bool   `json:"reviewed" doc:"Avis déjà donné"`
	FirstName     string `json:"first_name"`
	HasDriver     bool   `json:"has_driver" doc:"Le chauffeur peut être noté"`
	HasController bool   `json:"has_controller" doc:"Le contrôleur peut être noté"`
}

type ReviewInput struct {
	Rating         int16  `json:"rating" minimum:"1" maximum:"5"`
	Punctuality    *int16 `json:"punctuality,omitempty" minimum:"1" maximum:"5"`
	Comfort        *int16 `json:"comfort,omitempty" minimum:"1" maximum:"5"`
	Staff          *int16 `json:"staff,omitempty" minimum:"1" maximum:"5"`
	Cleanliness    *int16 `json:"cleanliness,omitempty" minimum:"1" maximum:"5"`
	Comment        string `json:"comment,omitempty" maxLength:"1000"`
	Driver         *int16 `json:"driver,omitempty" minimum:"1" maximum:"5" doc:"Chauffeur ; ignoré si le départ n'en a pas"`
	Controller     *int16 `json:"controller,omitempty" minimum:"1" maximum:"5" doc:"Contrôleur ; ignoré si le départ n'en a pas"`
	CrewComment    string `json:"crew_comment,omitempty" maxLength:"1000" doc:"Remarque sur l'équipage, réservée à la compagnie, jamais publiée"`
	PublishConsent bool   `json:"publish_consent" doc:"Accord pour publier l'avis avec le prénom et la ville"`
}

type PublicReview struct {
	ID          uuid.UUID `json:"id"`
	Rating      int16     `json:"rating"`
	Comment     string    `json:"comment"`
	Name        string    `json:"name" doc:"Prénom"`
	City        string    `json:"city"`
	Route       string    `json:"route"`
	CompanyName string    `json:"company_name"`
	Reply       string    `json:"reply,omitempty" doc:"Réponse de la compagnie"`
	CreatedAt   time.Time `json:"created_at"`
}

type PublicReviews struct {
	Average float64        `json:"average"`
	Total   int32          `json:"total"`
	Reviews []PublicReview `json:"reviews"`
}

type Review struct {
	ID                uuid.UUID  `json:"id"`
	Reference         string     `json:"reference"`
	BookingID         uuid.UUID  `json:"booking_id"`
	RouteName         string     `json:"route_name"`
	DepartureAt       time.Time  `json:"departure_at"`
	Rating            int16      `json:"rating"`
	Punctuality       *int16     `json:"punctuality,omitempty"`
	Comfort           *int16     `json:"comfort,omitempty"`
	Staff             *int16     `json:"staff,omitempty"`
	Cleanliness       *int16     `json:"cleanliness,omitempty"`
	Comment           string     `json:"comment"`
	Name              string     `json:"name"`
	City              string     `json:"city"`
	PublishConsent    bool       `json:"publish_consent"`
	Status            string     `json:"status" enum:"pending,published,hidden"`
	HiddenReason      string     `json:"hidden_reason,omitempty"`
	Reply             string     `json:"reply,omitempty"`
	RepliedAt         *time.Time `json:"replied_at,omitempty"`
	IncidentID        *uuid.UUID `json:"incident_id,omitempty"`
	IncidentReference string     `json:"incident_reference,omitempty"`
	Driver            *int16     `json:"driver,omitempty"`
	DriverName        string     `json:"driver_name,omitempty"`
	Controller        *int16     `json:"controller,omitempty"`
	ControllerName    string     `json:"controller_name,omitempty"`
	CrewComment       string     `json:"crew_comment,omitempty" doc:"Interne : jamais publié"`
	CreatedAt         time.Time  `json:"created_at"`
}

type ReviewStats struct {
	Total       int32   `json:"total"`
	Average     float64 `json:"average"`
	Positive    int32   `json:"positive" doc:"Notes de 4 ou 5"`
	Negative    int32   `json:"negative" doc:"Notes de 1 ou 2"`
	ToModerate  int32   `json:"to_moderate"`
	Replied     int32   `json:"replied"`
	Punctuality float64 `json:"punctuality"`
	Comfort     float64 `json:"comfort"`
	Staff       float64 `json:"staff"`
	Cleanliness float64 `json:"cleanliness"`
}

// CrewRating : notes reçues par un chauffeur ou un contrôleur.
type CrewRating struct {
	StaffID  uuid.UUID `json:"staff_id"`
	FullName string    `json:"full_name"`
	Role     string    `json:"role" enum:"driver,controller"`
	Total    int32     `json:"total"`
	Average  float64   `json:"average"`
	Negative int32     `json:"negative" doc:"Notes de 1 ou 2"`
}

type ReviewList struct {
	ReviewStats ReviewStats  `json:"stats" doc:"30 derniers jours"`
	Crew        []CrewRating `json:"crew" doc:"Notes de l'équipage, 90 derniers jours, les moins bien notés d'abord"`
	Reviews     []Review     `json:"reviews"`
}

func firstName(full string) string {
	if f := strings.Fields(full); len(f) > 0 {
		return f[0]
	}
	return "Voyageur"
}

// ---------------------------------------------------------------- Routes

func (h *Handler) Register(api huma.API) {
	h.registerPublic(api)
	h.registerAdmin(api)
}

func (h *Handler) invitation(ctx context.Context, q *store.Queries, token string) (store.ReviewInvitation, store.GetReviewTripRow, error) {
	inv, err := q.GetReviewInvitation(ctx, HashToken(token))
	if err != nil {
		return inv, store.GetReviewTripRow{}, apix.NotFound("Invitation")
	}
	trip, err := q.GetReviewTrip(ctx, inv.BookingID)
	return inv, trip, err
}

// myTrip : voyage d'une réservation du client connecté.
func (h *Handler) myTrip(ctx context.Context, q *store.Queries, p auth.Principal, bookingID uuid.UUID) (store.GetReviewTripRow, error) {
	trip, err := q.GetReviewTrip(ctx, bookingID)
	if database.IsNotFound(err) || (err == nil && (trip.CustomerID == nil || *trip.CustomerID != p.ID)) {
		return trip, apix.NotFound("Réservation")
	}
	return trip, err
}

// reviewable : voyage fait, depuis moins de 14 jours.
func reviewable(t store.GetReviewTripRow, now time.Time) bool {
	return t.Status == "confirmed" && t.Boarded && t.Arrived && now.Before(t.ArrivalAt.Add(InvitationValidity))
}

func low(rating *int16) bool { return rating != nil && *rating <= incidentThreshold }

// submit enregistre l'avis (un par réservation) ; une mauvaise note ouvre une réclamation.
func submit(ctx context.Context, q *store.Queries, t store.GetReviewTripRow, b ReviewInput) error {
	if t.DriverID == nil {
		b.Driver = nil
	}
	if t.ControllerID == nil {
		b.Controller = nil
	}
	rv, err := q.InsertReview(ctx, store.InsertReviewParams{
		CompanyID: t.CompanyID, BookingID: t.BookingID, DepartureID: t.DepartureID, RouteID: t.RouteID,
		AgencyID: t.OriginAgencyID, CustomerID: t.CustomerID, Rating: b.Rating, Punctuality: b.Punctuality,
		Comfort: b.Comfort, Staff: b.Staff, Cleanliness: b.Cleanliness, Comment: strings.TrimSpace(b.Comment),
		DisplayName: firstName(t.ContactName), City: t.OriginCity, PublishConsent: b.PublishConsent,
		DriverID: t.DriverID, DriverRating: b.Driver, ControllerID: t.ControllerID, ControllerRating: b.Controller,
		CrewComment: strings.TrimSpace(b.CrewComment),
	})
	if database.UniqueViolation(err) != "" {
		return huma.Error409Conflict("Merci, vous avez déjà donné votre avis pour ce voyage")
	}
	if err != nil {
		return err
	}
	if err := q.MarkReviewInvitationUsed(ctx, t.BookingID); err != nil {
		return err
	}
	if b.Rating <= incidentThreshold || low(b.Driver) || low(b.Controller) {
		return openIncident(ctx, q, t, rv)
	}
	return nil
}

func (h *Handler) registerPublic(api huma.API) {
	type tokenPath struct {
		Token string `path:"token" minLength:"20" maxLength:"64"`
	}

	huma.Register(api, apix.Op("get-review-invitation", http.MethodGet, "/v1/public/reviews/{token}", tag,
		"Invitation à donner son avis (lien reçu après le voyage)", apix.Public),
		func(ctx context.Context, in *tokenPath) (*struct{ Body Invitation }, error) {
			out := &struct{ Body Invitation }{}
			err := h.DB.Tx(ctx, database.System(), func(_ pgx.Tx, q *store.Queries) error {
				inv, t, err := h.invitation(ctx, q, in.Token)
				if err != nil {
					return err
				}
				out.Body = Invitation{CompanyName: t.CompanyName, Origin: t.OriginCity, Destination: t.DestinationCity,
					DepartureAt: t.DepartureAt, Reference: t.Reference, FirstName: firstName(t.ContactName),
					Reviewed: t.Reviewed, Expired: time.Now().After(inv.ExpiresAt),
					HasDriver: t.DriverID != nil, HasController: t.ControllerID != nil}
				return nil
			})
			return out, apix.Err(err)
		})

	huma.Register(api, apix.WithDescription(apix.Op("submit-review", http.MethodPost, "/v1/public/reviews/{token}", tag,
		"Donner son avis", apix.Public),
		"Un avis par réservation. Une note de 2 ou moins (globale, chauffeur ou contrôleur) ouvre une réclamation traitée par le service client. "+
			"L'avis n'est publié sur le site qu'avec l'accord du voyageur et après modération."),
		func(ctx context.Context, in *struct {
			Token string `path:"token" minLength:"20" maxLength:"64"`
			Body  ReviewInput
		}) (*struct{}, error) {
			err := h.DB.Tx(ctx, database.System(), func(_ pgx.Tx, q *store.Queries) error {
				inv, t, err := h.invitation(ctx, q, in.Token)
				if err != nil {
					return err
				}
				if !t.Reviewed && time.Now().After(inv.ExpiresAt) {
					return huma.Error410Gone("Ce lien a expiré")
				}
				return submit(ctx, q, t, in.Body)
			})
			return nil, apix.Err(err)
		})

	huma.Register(api, apix.Op("get-my-booking-review", http.MethodGet, "/v1/bookings/{id}/review", tag,
		"Puis-je noter ce voyage ?", apix.Customer),
		func(ctx context.Context, in *struct {
			ID uuid.UUID `path:"id"`
		}) (*struct{ Body BookingReview }, error) {
			p := auth.MustFromContext(ctx)
			out := &struct{ Body BookingReview }{}
			err := h.DB.Tx(ctx, database.System(), func(_ pgx.Tx, q *store.Queries) error {
				t, err := h.myTrip(ctx, q, p, in.ID)
				if err != nil {
					return err
				}
				out.Body = BookingReview{Allowed: !t.Reviewed && reviewable(t, time.Now()), Reviewed: t.Reviewed,
					FirstName: firstName(t.ContactName), HasDriver: t.DriverID != nil, HasController: t.ControllerID != nil}
				return nil
			})
			return out, apix.Err(err)
		})

	huma.Register(api, apix.WithDescription(apix.Op("submit-my-booking-review", http.MethodPost, "/v1/bookings/{id}/review", tag,
		"Noter son voyage depuis son compte", apix.Customer),
		"Possible dès que le car a atteint l'arrêt de descente du voyageur, pendant 14 jours. Mêmes règles que `submit-review`."),
		func(ctx context.Context, in *struct {
			ID   uuid.UUID `path:"id"`
			Body ReviewInput
		}) (*struct{}, error) {
			p := auth.MustFromContext(ctx)
			err := h.DB.Tx(ctx, database.System(), func(_ pgx.Tx, q *store.Queries) error {
				t, err := h.myTrip(ctx, q, p, in.ID)
				if err != nil {
					return err
				}
				if !t.Reviewed && !reviewable(t, time.Now()) {
					return huma.Error409Conflict("Vous pourrez noter ce voyage une fois arrivé, pendant 14 jours")
				}
				return submit(ctx, q, t, in.Body)
			})
			return nil, apix.Err(err)
		})

	huma.Register(api, apix.Op("list-public-reviews", http.MethodGet, "/v1/public/reviews", tag,
		"Avis publiés (site public)", apix.Public),
		func(ctx context.Context, in *struct {
			Limit    int32     `query:"limit" minimum:"1" maximum:"30" default:"6"`
			RouteID  uuid.UUID `query:"route_id"`
			AgencyID uuid.UUID `query:"agency_id"`
		}) (*struct {
			CacheControl string `header:"Cache-Control"`
			Body         PublicReviews
		}, error) {
			var route, agency *uuid.UUID
			if in.RouteID != uuid.Nil {
				route = &in.RouteID
			}
			if in.AgencyID != uuid.Nil {
				agency = &in.AgencyID
			}
			out := &struct {
				CacheControl string `header:"Cache-Control"`
				Body         PublicReviews
			}{CacheControl: "public, max-age=300", Body: PublicReviews{Reviews: []PublicReview{}}}
			err := h.DB.Tx(ctx, database.Public(), func(_ pgx.Tx, q *store.Queries) error {
				sum, err := q.PublishedReviewSummary(ctx, store.PublishedReviewSummaryParams{RouteID: route, AgencyID: agency})
				if err != nil {
					return err
				}
				out.Body.Average, out.Body.Total = sum.Average, sum.Total
				rows, err := q.ListPublishedReviews(ctx, store.ListPublishedReviewsParams{RouteID: route, AgencyID: agency, Lim: in.Limit})
				for _, r := range rows {
					out.Body.Reviews = append(out.Body.Reviews, PublicReview{ID: r.ID, Rating: r.Rating, Comment: r.Comment,
						Name: r.DisplayName, City: r.City, Route: r.OriginCity + " → " + r.DestinationCity,
						CompanyName: r.CompanyName, Reply: r.Reply, CreatedAt: r.CreatedAt})
				}
				return err
			})
			return out, apix.Err(err)
		})
}

// openIncident : une mauvaise note devient une réclamation suivie par le service client.
func openIncident(ctx context.Context, q *store.Queries, inv store.GetReviewTripRow, rv store.Review) error {
	desc := fmt.Sprintf("Avis client : note %d/5 pour le voyage %s → %s du %s.", rv.Rating, inv.OriginCity, inv.DestinationCity,
		inv.DepartureAt.In(time.FixedZone("WAT", 3600)).Format("02/01/2006 15h04"))
	for _, c := range []struct {
		label  string
		rating *int16
	}{{"Chauffeur", rv.DriverRating}, {"Contrôleur", rv.ControllerRating}} {
		if c.rating != nil {
			desc += fmt.Sprintf(" %s : %d/5.", c.label, *c.rating)
		}
	}
	if rv.CrewComment != "" {
		desc += "\n\nSur l'équipage : « " + rv.CrewComment + " »"
	}
	if rv.Comment != "" {
		desc += "\n\n« " + rv.Comment + " »"
	}
	b, err := q.GetBooking(ctx, inv.BookingID)
	if err != nil {
		return err
	}
	i, err := q.InsertIncident(ctx, store.InsertIncidentParams{
		CompanyID: inv.CompanyID, Reference: refgen.Incident(), SubjectType: "booking", BookingID: &inv.BookingID,
		Category: "other", Description: desc, ReporterType: "customer", ReporterName: b.ContactName,
		ReporterPhone: b.ContactPhone, ReporterCustomerID: b.CustomerID, Priority: "high",
	})
	if err != nil {
		return err
	}
	if err := q.InsertIncidentEvent(ctx, store.InsertIncidentEventParams{
		CompanyID: inv.CompanyID, IncidentID: i.ID, AuthorType: "system", AuthorName: "Avis voyageur",
		Action: "created", Note: "Réclamation ouverte automatiquement après un avis négatif.", IsPublic: false,
	}); err != nil {
		return err
	}
	return q.SetReviewIncident(ctx, store.SetReviewIncidentParams{ID: rv.ID, IncidentID: &i.ID})
}

func toReview(r store.ListReviewsRow) Review {
	return Review{ID: r.ID, Reference: r.Reference, BookingID: r.BookingID, RouteName: r.RouteName, DepartureAt: r.DepartureAt,
		Rating: r.Rating, Punctuality: r.Punctuality, Comfort: r.Comfort, Staff: r.Staff, Cleanliness: r.Cleanliness,
		Comment: r.Comment, Name: r.DisplayName, City: r.City, PublishConsent: r.PublishConsent, Status: r.Status,
		HiddenReason: r.HiddenReason, Reply: r.Reply, RepliedAt: r.RepliedAt, IncidentID: r.IncidentID,
		IncidentReference: deref(r.IncidentReference), CreatedAt: r.CreatedAt,
		Driver: r.DriverRating, DriverName: r.DriverName, Controller: r.ControllerRating, ControllerName: r.ControllerName,
		CrewComment: r.CrewComment}
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

func (h *Handler) registerAdmin(api huma.API) {
	huma.Register(api, apix.Op("list-reviews", http.MethodGet, "/v1/admin/reviews", tag, "Avis des voyageurs", apix.Staff, moderators...),
		func(ctx context.Context, in *struct {
			apix.Page
			Status    string `query:"status" enum:"pending,published,hidden,"`
			MaxRating int32  `query:"max_rating" minimum:"0" maximum:"5" doc:"Ex. 2 : avis négatifs seulement"`
		}) (*struct{ Body ReviewList }, error) {
			p := auth.MustFromContext(ctx)
			params := store.ListReviewsParams{CompanyID: p.CompanyID, Status: apix.NilIfEmpty(in.Status), Lim: in.Limit, Off: in.Offset}
			if in.MaxRating > 0 {
				params.MaxRating = &in.MaxRating
			}
			out := &struct{ Body ReviewList }{Body: ReviewList{Reviews: []Review{}, Crew: []CrewRating{}}}
			err := h.DB.Tx(ctx, p.Tenant(), func(_ pgx.Tx, q *store.Queries) error {
				s, err := q.ReviewStats(ctx, store.ReviewStatsParams{CompanyID: p.CompanyID, Since: time.Now().AddDate(0, 0, -30)})
				if err != nil {
					return err
				}
				out.Body.ReviewStats = ReviewStats{Total: s.Total, Average: s.Average, Positive: s.Positive, Negative: s.Negative,
					ToModerate: s.ToModerate, Replied: s.Replied, Punctuality: s.Punctuality, Comfort: s.Comfort,
					Staff: s.Staff, Cleanliness: s.Cleanliness}
				crew, err := q.CrewRatings(ctx, store.CrewRatingsParams{CompanyID: p.CompanyID, Since: time.Now().AddDate(0, 0, -90)})
				if err != nil {
					return err
				}
				for _, c := range crew {
					out.Body.Crew = append(out.Body.Crew, CrewRating(c))
				}
				rows, err := q.ListReviews(ctx, params)
				for _, r := range rows {
					out.Body.Reviews = append(out.Body.Reviews, toReview(r))
				}
				return err
			})
			return out, apix.Err(err)
		})

	huma.Register(api, apix.WithDescription(apix.Op("moderate-review", http.MethodPut, "/v1/admin/reviews/{id}", tag,
		"Publier, masquer ou répondre à un avis", apix.Staff, moderators...),
		"La modération ne modifie jamais le texte du voyageur : elle le publie ou le masque (motif). "+
			"La réponse de la compagnie est publiée sous l'avis."),
		func(ctx context.Context, in *struct {
			ID   uuid.UUID `path:"id"`
			Body struct {
				Status       string `json:"status" enum:"pending,published,hidden"`
				HiddenReason string `json:"hidden_reason,omitempty" maxLength:"200"`
				Reply        string `json:"reply,omitempty" maxLength:"1000"`
			}
		}) (*struct{}, error) {
			p := auth.MustFromContext(ctx)
			b := in.Body
			err := h.DB.Tx(ctx, p.Tenant(), func(_ pgx.Tx, q *store.Queries) error {
				before, err := q.GetReview(ctx, in.ID)
				if err != nil || before.CompanyID != p.CompanyID {
					return apix.NotFound("Avis")
				}
				if b.Status == "published" && !before.PublishConsent {
					return huma.Error422UnprocessableEntity("Le voyageur n'a pas autorisé la publication de cet avis")
				}
				if b.Status == "hidden" && strings.TrimSpace(b.HiddenReason) == "" {
					return huma.Error422UnprocessableEntity("Indiquez le motif du masquage")
				}
				staffID := p.ID
				after, err := q.ModerateReview(ctx, store.ModerateReviewParams{ID: in.ID, CompanyID: p.CompanyID, Status: b.Status,
					HiddenReason: strings.TrimSpace(b.HiddenReason), Reply: strings.TrimSpace(b.Reply), StaffID: &staffID})
				if err != nil {
					return err
				}
				return apix.Audit(ctx, q, &p.CompanyID, "review.moderated", "review", in.ID.String(),
					map[string]any{"status": before.Status, "reply": before.Reply},
					map[string]any{"status": after.Status, "reply": after.Reply, "hidden_reason": after.HiddenReason})
			})
			return nil, apix.Err(err)
		})
}
