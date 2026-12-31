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
	"busvoyage/internal/store"
)

// TripProgress : suivi du voyage pour le voyageur (arrêts prévus, arrêts réels, arrêts imprévus, retard).
type TripProgress struct {
	DepartureStatus string          `json:"departure_status"`
	BoardingSeq     int32           `json:"boarding_seq" doc:"Arrêt de montée du voyageur"`
	AlightingSeq    int32           `json:"alighting_seq" doc:"Arrêt de descente du voyageur"`
	Stops           []DepartureStop `json:"stops"`
	Visits          []StopVisitView `json:"visits" doc:"Arrêts déclarés par le contrôleur, heures réelles (arrêts imprévus : motif)"`
	DelayMinutes    int             `json:"delay_minutes" doc:"Retard constaté au dernier départ d'arrêt (0 : à l'heure ou pas encore parti)"`
	UpdatedAt       time.Time       `json:"updated_at"`
	ShareURL        string          `json:"share_url" doc:"Lien de suivi sans compte, à partager avec ses proches"`
}

// PublicTrip : avancement d'un car pour toute personne qui a le lien. Aucun nom, aucune position GPS ;
// remarques du contrôleur : seulement le lieu et la durée d'une pause, d'une descente ou d'une montée (publicNote).
type PublicTrip struct {
	CompanyName     string          `json:"company_name"`
	Origin          string          `json:"origin_city"`
	Destination     string          `json:"destination_city"`
	DepartureAt     time.Time       `json:"departure_at"`
	DepartureStatus string          `json:"departure_status"`
	Stops           []DepartureStop `json:"stops"`
	Visits          []StopVisitView `json:"visits" doc:"Arrêts déclarés par le contrôleur : heures, motif, et lieu ou durée (note) d'une pause, d'une descente ou d'une montée"`
	DelayMinutes    int             `json:"delay_minutes"`
	UpdatedAt       time.Time       `json:"updated_at"`
}

// TrackURL : page publique de suivi d'un départ.
func (h *Handler) TrackURL(d store.Departure) string { return h.WebURL + "/suivi/" + d.TrackToken }

// trackExpired : le lien s'éteint 24 h après l'arrivée prévue (72 h si le car n'est toujours pas déclaré arrivé).
func trackExpired(d store.Departure, now time.Time) bool {
	limit := 24 * time.Hour
	if d.Status == "departed" {
		limit = 72 * time.Hour
	}
	return now.After(d.ArrivalEta.Add(limit))
}

// delayOf : retard au dernier arrêt quitté (heure réelle − heure prévue − pause).
func delayOf(stops []DepartureStop, visits []StopVisitView) int {
	byseq := map[int]DepartureStop{}
	for _, s := range stops {
		byseq[s.Seq] = s
	}
	delay := 0
	for _, v := range visits {
		if v.Seq == nil || v.DepartedAt == nil {
			continue
		}
		st, ok := byseq[int(*v.Seq)]
		if !ok {
			continue
		}
		planned := st.ScheduledAt.Add(time.Duration(st.PauseMinutes) * time.Minute)
		delay = max(int(v.DepartedAt.Sub(planned).Minutes()), 0)
	}
	return delay
}

// publicNote : lieu et durée d'un arrêt normal, saisis pour les voyageurs. La remarque d'un incident
// (contrôle, panne…) peut citer une personne : elle reste réservée aux voyageurs du car et à la compagnie.
func publicNote(v StopVisitView) string {
	switch v.Reason {
	case "pause", "dropoff", "pickup":
		return v.Note
	}
	return ""
}

func (h *Handler) registerTracking(api huma.API) {
	huma.Register(api, apix.WithDescription(apix.Op("get-public-trip", http.MethodGet, "/v1/public/trips/{token}", tagPublic,
		"Suivi d'un car par lien partagé (sans compte)", apix.Public),
		"Le jeton vient de `share_url` (voyageur) ou `track_url` (personnel). Ne renvoie que l'avancement du car : aucun nom de "+
			"voyageur ou d'employé, aucune position ; la remarque du contrôleur n'est donnée que pour une pause, une descente ou une montée (lieu, durée). Le lien expire 24 h après l'arrivée prévue (410)."),
		func(ctx context.Context, in *struct {
			Token string `path:"token" minLength:"32" maxLength:"32"`
		}) (*struct{ Body PublicTrip }, error) {
			out := &struct{ Body PublicTrip }{}
			err := h.DB.Tx(ctx, database.System(), func(_ pgx.Tx, q *store.Queries) error {
				d, err := q.GetDepartureByTrackToken(ctx, in.Token)
				if database.IsNotFound(err) {
					return apix.NotFound("Voyage")
				}
				if err != nil {
					return err
				}
				if trackExpired(d, time.Now()) {
					return huma.Error410Gone("Ce voyage est terminé : le lien de suivi n'est plus actif")
				}
				info, err := q.GetDepartureDetail(ctx, d.ID)
				if err != nil {
					return err
				}
				out.Body = PublicTrip{CompanyName: info.CompanyName, Origin: info.OriginCity, Destination: info.DestinationCity,
					DepartureAt: d.DepartureAt, DepartureStatus: d.Status, UpdatedAt: time.Now()}
				if out.Body.Stops, err = LoadStops(ctx, q, d.ID); err != nil {
					return err
				}
				visits, err := LoadVisits(ctx, q, d.ID)
				if err != nil {
					return err
				}
				out.Body.DelayMinutes = delayOf(out.Body.Stops, visits)
				out.Body.Visits = make([]StopVisitView, 0, len(visits))
				for _, v := range visits {
					out.Body.Visits = append(out.Body.Visits, StopVisitView{ID: v.ID, Seq: v.Seq, Reason: v.Reason,
						ArrivedAt: v.ArrivedAt, DepartedAt: v.DepartedAt, PlannedAt: v.PlannedAt, Note: publicNote(v)})
				}
				return nil
			})
			return out, apix.Err(err)
		})

	huma.Register(api, apix.WithDescription(apix.Op("get-my-booking-trip", http.MethodGet, "/v1/bookings/{id}/trip", tagPublic,
		"Suivi du voyage (arrêts et retards)", apix.Customer),
		"Arrêts du départ avec heures prévues, et arrêts réellement effectués déclarés par le contrôleur "+
			"(heures d'arrivée et de départ, arrêts imprévus avec leur motif). Mis à jour en direct."),
		func(ctx context.Context, in *struct {
			ID uuid.UUID `path:"id"`
		}) (*struct{ Body TripProgress }, error) {
			p := auth.MustFromContext(ctx)
			out := &struct{ Body TripProgress }{}
			err := h.DB.Tx(ctx, database.Customer(), func(_ pgx.Tx, q *store.Queries) error {
				b, err := q.GetBooking(ctx, in.ID)
				if err != nil || b.CustomerID == nil || *b.CustomerID != p.ID {
					return apix.NotFound("Réservation")
				}
				d, err := q.GetDeparture(ctx, b.DepartureID)
				if err != nil {
					return err
				}
				out.Body = TripProgress{DepartureStatus: d.Status, BoardingSeq: b.BoardingSeq, AlightingSeq: b.AlightingSeq, UpdatedAt: time.Now(),
					ShareURL: h.TrackURL(d)}
				if out.Body.Stops, err = LoadStops(ctx, q, d.ID); err != nil {
					return err
				}
				if out.Body.Visits, err = LoadVisits(ctx, q, d.ID); err != nil {
					return err
				}
				out.Body.DelayMinutes = delayOf(out.Body.Stops, out.Body.Visits)
				return nil
			})
			return out, apix.Err(err)
		})
}
