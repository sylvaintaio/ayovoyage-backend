package departure

import (
	"context"
	"net/http"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"busvoyage/internal/auth"
	"busvoyage/internal/platform/apix"
	"busvoyage/internal/platform/database"
	"busvoyage/internal/segment"
	"busvoyage/internal/store"
)

// ticketLinkTTL : durée de vie du lien d'un billet vendu à bord, après l'arrivée prévue du car.
const ticketLinkTTL = 30 * 24 * time.Hour

// PublicTicket : billet d'un voyageur, sans son nom.
type PublicTicket struct {
	TicketNumber string `json:"ticket_number"`
	SeatLabel    string `json:"seat_label"`
	Status       string `json:"status"`
	QRPayload    string `json:"qr_payload" doc:"À présenter lors d'un contrôle"`
}

// PublicSale : achat fait à bord, pour qui a scanné le QR code du reçu. Ni nom, ni téléphone, ni e-mail.
type PublicSale struct {
	Reference       string         `json:"reference"`
	Status          string         `json:"status" doc:"pending : paiement Mobile Money attendu ; confirmed : billets émis"`
	CompanyName     string         `json:"company_name"`
	Origin          string         `json:"origin_city"`
	Destination     string         `json:"destination_city"`
	DepartureAt     time.Time      `json:"departure_at" doc:"Heure prévue à l'arrêt de montée"`
	ArrivalEta      time.Time      `json:"arrival_eta" doc:"Heure prévue à l'arrêt de descente"`
	DepartureStatus string         `json:"departure_status"`
	Tickets         []PublicTicket `json:"tickets"`
	TotalAmount     int64          `json:"total_amount"`
	Currency        string         `json:"currency"`
	TrackToken      string         `json:"track_token,omitempty" doc:"Suivi du car (GET /v1/public/trips/{token}) ; absent quand le voyage est terminé"`
	Claimable       bool           `json:"claimable" doc:"Achat sans compte : peut être ajouté aux voyages d'un client connecté"`
}

// saleByLink : achat du lien, avec son départ. Vente faite sans réseau : inconnue (404) tant que le téléphone du
// contrôleur ne l'a pas envoyée.
func saleByLink(ctx context.Context, q *store.Queries, token string, now time.Time) (store.Booking, store.Departure, error) {
	b, err := q.GetBookingByShareToken(ctx, &token)
	if database.IsNotFound(err) {
		issue, err := q.OnboardIssueHasTicket(ctx, token)
		if err != nil {
			return b, store.Departure{}, err
		}
		if issue {
			return b, store.Departure{}, huma.Error409Conflict("Cette vente doit être régularisée par la compagnie : adressez-vous au contrôleur ou à une agence")
		}
		return b, store.Departure{}, apix.NotFound("Billet")
	}
	if err != nil {
		return b, store.Departure{}, err
	}
	d, err := q.GetDeparture(ctx, b.DepartureID)
	if err != nil {
		return b, d, err
	}
	if now.After(d.ArrivalEta.Add(ticketLinkTTL)) {
		return b, d, huma.Error410Gone("Ce voyage est terminé depuis longtemps : le lien du billet n'est plus actif")
	}
	return b, d, nil
}

func (h *Handler) registerTicketLink(api huma.API) {
	huma.Register(api, apix.WithDescription(apix.Op("get-public-ticket", http.MethodGet, "/v1/public/tickets/{token}", tagPublic,
		"Billets achetés à bord, par le lien du reçu (sans compte)", apix.Public),
		"Le jeton vient du QR code du reçu (`ticket_token` de la vente). Ne renvoie ni nom, ni téléphone, ni e-mail. "+
			"404 : vente pas encore envoyée par le téléphone du contrôleur (réessayer) ; 409 : vente à régulariser ; "+
			"410 : lien éteint 30 jours après l'arrivée prévue."),
		func(ctx context.Context, in *struct {
			Token string `path:"token" minLength:"32" maxLength:"32"`
		}) (*struct{ Body PublicSale }, error) {
			out := &struct{ Body PublicSale }{}
			err := h.DB.Tx(ctx, database.System(), func(_ pgx.Tx, q *store.Queries) error {
				now := time.Now()
				b, d, err := saleByLink(ctx, q, in.Token, now)
				if err != nil {
					return err
				}
				info, err := q.GetDepartureDetail(ctx, d.ID)
				if err != nil {
					return err
				}
				// Trajet du voyageur (montée → descente), pas les extrémités de la ligne.
				if err := segment.ForBooking(ctx, q, &info, b.ID); err != nil {
					return err
				}
				out.Body = PublicSale{Reference: b.Reference, Status: b.Status, CompanyName: info.CompanyName, Origin: info.OriginCity,
					Destination: info.DestinationCity, DepartureAt: info.DepartureAt, ArrivalEta: info.ArrivalEta, DepartureStatus: d.Status,
					Tickets: []PublicTicket{}, TotalAmount: b.TotalAmount, Currency: b.Currency,
					Claimable: b.CustomerID == nil && b.Status == "confirmed"}
				if !trackExpired(d, now) {
					out.Body.TrackToken = d.TrackToken
				}
				tickets, err := q.ListBookingTickets(ctx, b.ID)
				if err != nil {
					return err
				}
				for _, t := range tickets {
					out.Body.Tickets = append(out.Body.Tickets, PublicTicket{TicketNumber: t.TicketNumber, SeatLabel: t.SeatLabel,
						Status: t.Status, QRPayload: t.QrPayload})
				}
				return nil
			})
			return out, apix.Err(err)
		})

	huma.Register(api, apix.WithDescription(apix.Op("claim-onboard-ticket", http.MethodPost, "/v1/bookings/claim", tagPublic,
		"Ajouter à mes voyages un achat fait à bord", apix.Customer),
		"Rattache au client connecté l'achat du lien `ticket_token`. Le premier compte le garde ; un achat fait avec un "+
			"téléphone ou un e-mail appartient déjà au compte correspondant (409). Renvoyer la demande est sans effet."),
		func(ctx context.Context, in *struct {
			Body struct {
				TicketToken string `json:"ticket_token" minLength:"32" maxLength:"32"`
			}
		}) (*struct {
			Body struct {
				BookingID uuid.UUID `json:"booking_id"`
			}
		}, error) {
			p := auth.MustFromContext(ctx)
			out := &struct {
				Body struct {
					BookingID uuid.UUID `json:"booking_id"`
				}
			}{}
			err := h.DB.Tx(ctx, database.System(), func(_ pgx.Tx, q *store.Queries) error {
				b, _, err := saleByLink(ctx, q, in.Body.TicketToken, time.Now())
				if err != nil {
					return err
				}
				out.Body.BookingID = b.ID
				if b.CustomerID != nil && *b.CustomerID == p.ID {
					return nil
				}
				if b.CustomerID == nil && b.Status != "confirmed" {
					return huma.Error409Conflict("Cet achat n'est pas confirmé : il ne peut pas être ajouté à vos voyages")
				}
				// Une seule requête conditionnelle : deux demandes simultanées ne peuvent pas réussir toutes les deux.
				n, err := q.ClaimBooking(ctx, store.ClaimBookingParams{ID: b.ID, CustomerID: &p.ID})
				if err != nil {
					return err
				}
				if n == 0 {
					return huma.Error409Conflict("Cet achat est déjà rattaché à un compte. S'il s'agit du vôtre, connectez-vous avec le numéro ou l'e-mail donné au contrôleur.")
				}
				if err := q.ClaimBookingInvoices(ctx, store.ClaimBookingInvoicesParams{BookingID: &b.ID, CustomerID: &p.ID}); err != nil {
					return err
				}
				return apix.Audit(ctx, q, &b.CompanyID, "booking.claimed", "booking", b.ID.String(), nil,
					map[string]any{"reference": b.Reference, "customer_id": p.ID})
			})
			return out, apix.Err(err)
		})
}
