package payment

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverpgxv5"

	"busvoyage/internal/auth"
	"busvoyage/internal/booking"
	"busvoyage/internal/config"
	"busvoyage/internal/jobs"
	"busvoyage/internal/platform/database"
	"busvoyage/internal/seed"
	"busvoyage/internal/store"
	"busvoyage/internal/testdb"
	"busvoyage/internal/ticket"
	"busvoyage/internal/ticketsign"
)

// fakeProvider : fournisseur dont le test choisit la réponse, paiement par paiement.
type fakeProvider struct{ states map[string]State }

func (*fakeProvider) Name() string { return "fedapay" }
func (*fakeProvider) Initiate(_ context.Context, r InitiateRequest) (InitiateResult, error) {
	return InitiateResult{ProviderReference: r.PaymentID.String(), CheckoutURL: "https://pay.test/" + r.PaymentID.String()}, nil
}
func (f *fakeProvider) FetchStatus(_ context.Context, ref string) (Status, error) {
	st := f.states[ref]
	if st == "" {
		st = StatePending
	}
	return Status{Reference: ref, State: st}, nil
}
func (*fakeProvider) VerifyWebhook(string, []byte) (string, string, error) { return "", "", nil }

type env struct {
	t     *testing.T
	db    *database.DB
	pay   *Service
	book  *booking.Service
	prov  *fakeProvider
	queue *jobs.Queue
	cust  auth.Principal
	admin auth.Principal
	agent auth.Principal
	desk  uuid.UUID
	deps  []uuid.UUID
}

func newEnv(t *testing.T) *env {
	db := testdb.New(t)
	ctx := context.Background()
	rc, err := river.NewClient(riverpgxv5.New(db.Pool), &river.Config{})
	if err != nil {
		t.Fatal(err)
	}
	queue := &jobs.Queue{}
	queue.SetClient(rc)
	signer, _, err := ticketsign.New("k1", nil)
	if err != nil {
		t.Fatal(err)
	}
	cfg := config.Config{DefaultCountryCode: "229"}
	e := &env{t: t, db: db, prov: &fakeProvider{states: map[string]State{}}, queue: queue}
	e.book = &booking.Service{DB: db, Cfg: cfg, Tickets: &ticket.Service{DB: db, Signer: signer}, Queue: queue}
	e.pay = &Service{DB: db, Cfg: cfg, Bookings: e.book, Providers: map[string]Provider{"fedapay": e.prov}}
	e.book.SyncPayments = e.pay.SyncBooking
	staff := func(q *store.Queries, email string) auth.Principal {
		s, err := q.GetStaffByEmail(ctx, email)
		if err != nil {
			t.Fatal(err)
		}
		return auth.Principal{Type: auth.SubjectStaff, ID: s.ID, CompanyID: s.CompanyID, AgencyID: s.AgencyID, Role: s.Role}
	}
	if err := db.Tx(ctx, database.System(), func(tx pgx.Tx, q *store.Queries) error {
		c, err := q.UpsertCustomerByEmail(ctx, store.UpsertCustomerByEmailParams{Email: "client@test.bj", FullName: "Awa D", ReferralCode: "AAAAAAA"})
		if err != nil {
			return err
		}
		e.cust = auth.Principal{Type: auth.SubjectCustomer, ID: c.ID}
		e.admin, e.agent = staff(q, seed.AdminEmail), staff(q, seed.AgentEmail)
		e.desk = *staff(q, seed.CashierEmail).AgencyID
		rows, err := tx.Query(ctx, "SELECT id FROM departures WHERE status = 'scheduled' AND departure_at > now() + interval '30 hours' ORDER BY departure_at LIMIT 6")
		if err != nil {
			return err
		}
		e.deps, err = pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return e
}

func (e *env) must(err error) {
	e.t.Helper()
	if err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) reserve(dep int) uuid.UUID {
	e.t.Helper()
	b, err := e.book.CreateForCustomer(context.Background(), e.cust, "web", booking.CreateInput{DepartureID: e.deps[dep],
		ContactName: "Awa D", ContactPhone: "0197000001", Passengers: []booking.PassengerInput{{Name: "Awa D"}}})
	e.must(err)
	return b.ID
}

func (e *env) start(b uuid.UUID, payer, key string) Payment {
	e.t.Helper()
	p, err := e.pay.Initiate(context.Background(), e.cust, b, "fedapay", "mobile_money", payer, key)
	e.must(err)
	return p
}

func (e *env) settle(p Payment, st State) {
	e.t.Helper()
	e.prov.states[p.ID.String()] = st
	_, err := e.pay.Reconcile(context.Background(), p.ID)
	e.must(err)
}

func (e *env) count(sql string, args ...any) int {
	e.t.Helper()
	return testdb.One[int](e.t, e.db, "SELECT ("+sql+")::int", args...)
}

func (e *env) status(b uuid.UUID) string {
	e.t.Helper()
	return testdb.One[string](e.t, e.db, "SELECT status FROM bookings WHERE id = $1", b)
}

func (e *env) check(what string, got, want any) {
	e.t.Helper()
	if got != want {
		e.t.Errorf("%s : %v, attendu %v", what, got, want)
	}
}

const (
	refundsOf = "SELECT count(*) FROM refunds WHERE booking_id = $1"
	validOf   = "SELECT count(*) FROM tickets WHERE booking_id = $1 AND status = 'valid'"
)

func TestPaymentSafety(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()

	t.Run("deux paiements réussis : le second est remboursé, le billet reste valable", func(t *testing.T) {
		e.t = t
		b := e.reserve(0)
		p1 := e.start(b, "", "cle-000001")
		p2 := e.start(b, "+22997000002", "cle-000002") // autre numéro : autre paiement
		if p1.ID == p2.ID {
			t.Fatal("un autre numéro doit ouvrir un autre paiement")
		}
		e.settle(p1, StateSucceeded)
		e.settle(p2, StateSucceeded)
		e.settle(p2, StateSucceeded) // notification répétée
		e.check("réservation", e.status(b), "confirmed")
		e.check("billets", e.count(validOf, b), 1)
		e.check("remboursements", e.count(refundsOf, b), 1)
		e.check("remboursement du second paiement", e.count("SELECT count(*) FROM refunds WHERE payment_id = $1 AND duplicate AND amount = "+
			"(SELECT total_amount FROM bookings WHERE id = $2)", p2.ID, b), 1)
	})

	t.Run("même numéro : le paiement en cours est repris, pas doublé", func(t *testing.T) {
		e.t = t
		b := e.reserve(0)
		p1, p2 := e.start(b, "", "cle-000010"), e.start(b, "", "cle-000011")
		e.check("paiement", p2.ID, p1.ID)
	})

	t.Run("payé mais notification en retard : aucun second paiement", func(t *testing.T) {
		e.t = t
		b := e.reserve(0)
		p1 := e.start(b, "", "cle-000020")
		e.prov.states[p1.ID.String()] = StateSucceeded
		_, err := e.pay.Initiate(ctx, e.cust, b, "fedapay", "mobile_money", "+22997000003", "cle-000021")
		e.check("refus", code(err), http.StatusConflict)
		e.check("réservation", e.status(b), "confirmed")
		e.check("paiements", e.count("SELECT count(*) FROM payments WHERE booking_id = $1", b), 1)
	})

	t.Run("paiement refusé : réessayer avec la même clé ouvre un nouveau paiement", func(t *testing.T) {
		e.t = t
		b := e.reserve(0)
		p1 := e.start(b, "", "cle-000030")
		e.settle(p1, StateFailed)
		p2 := e.start(b, "", "cle-000030")
		if p2.ID == p1.ID || p2.Status != "pending" || p2.CheckoutURL == nil {
			t.Fatalf("nouveau paiement attendu, reçu %+v", p2)
		}
		p3 := e.start(b, "", "cle-000030") // renvoi réseau
		e.check("renvoi", p3.ID, p2.ID)
		e.settle(p2, StateSucceeded)
		e.check("réservation", e.status(b), "confirmed")
	})

	t.Run("paiement refusé puis réussi chez le fournisseur : pris en compte", func(t *testing.T) {
		e.t = t
		b := e.reserve(0)
		p := e.start(b, "", "cle-000040")
		e.settle(p, StateFailed)
		e.must(e.db.Tx(ctx, database.System(), func(tx pgx.Tx, q *store.Queries) error {
			pay, err := q.GetPaymentForUpdate(ctx, p.ID)
			if err != nil {
				return err
			}
			_, err = e.pay.apply(ctx, tx, q, pay, Status{State: StateSucceeded, Amount: pay.Amount, Currency: pay.Currency})
			return err
		}))
		e.check("réservation", e.status(b), "confirmed")
	})

	t.Run("guichet : réservation déjà payée en ligne, l'encaissement est refusé", func(t *testing.T) {
		e.t = t
		b := e.reserve(1)
		p := e.start(b, "", "cle-000050")
		e.prov.states[p.ID.String()] = StateSucceeded
		_, err := e.book.Collect(ctx, e.admin, b, booking.CollectInput{Method: "cash", AgencyID: &e.desk})
		e.check("refus", code(err), http.StatusConflict)
		e.check("réservation", e.status(b), "confirmed")
		e.check("espèces", e.count("SELECT count(*) FROM payments WHERE booking_id = $1 AND provider = 'cash'", b), 0)
	})

	t.Run("guichet puis paiement en ligne : le paiement en ligne est remboursé", func(t *testing.T) {
		e.t = t
		b := e.reserve(1)
		p := e.start(b, "", "cle-000060")
		_, err := e.book.Collect(ctx, e.admin, b, booking.CollectInput{Method: "cash", AgencyID: &e.desk})
		e.must(err)
		e.settle(p, StateSucceeded)
		e.check("réservation", e.status(b), "confirmed")
		e.check("remboursement", e.count("SELECT count(*) FROM refunds WHERE payment_id = $1 AND duplicate", p.ID), 1)
	})

	t.Run("notification perdue : la tâche de rattrapage confirme la réservation", func(t *testing.T) {
		e.t = t
		b := e.reserve(2)
		p := e.start(b, "", "cle-000070")
		e.prov.states[p.ID.String()] = StateSucceeded
		testdb.Exec(t, e.db, "UPDATE payments SET created_at = now() - interval '5 minutes' WHERE id = $1", p.ID)
		w := &ReconcileWorker{S: e.pay}
		e.must(w.Work(ctx, nil))
		e.check("réservation", e.status(b), "confirmed")
	})

	expire := func(b uuid.UUID) {
		testdb.Exec(t, e.db, "UPDATE bookings SET expires_at = now() - interval '1 minute' WHERE id = $1", b)
		e.must((&booking.ExpireWorker{DB: e.db, Queue: e.queue}).Work(ctx, nil))
	}

	t.Run("paiement tardif, places encore libres : réservation confirmée", func(t *testing.T) {
		e.t = t
		b := e.reserve(2)
		p := e.start(b, "", "cle-000080")
		expire(b)
		e.settle(p, StateSucceeded)
		e.check("réservation", e.status(b), "confirmed")
		e.check("remboursements", e.count(refundsOf, b), 0)
	})

	t.Run("paiement tardif, départ annulé : remboursé, aucun billet", func(t *testing.T) {
		e.t = t
		b := e.reserve(3)
		p := e.start(b, "", "cle-000090")
		expire(b)
		testdb.Exec(t, e.db, "UPDATE departures SET status = 'cancelled' WHERE id = $1", e.deps[3])
		e.settle(p, StateSucceeded)
		e.check("réservation", e.status(b), "expired")
		e.check("billets", e.count(validOf, b), 0)
		e.check("remboursement", e.count("SELECT count(*) FROM refunds WHERE payment_id = $1 AND NOT duplicate", p.ID), 1)
	})

	t.Run("paiement tardif, car déjà passé : remboursé", func(t *testing.T) {
		e.t = t
		b := e.reserve(4)
		p := e.start(b, "", "cle-000100")
		expire(b)
		testdb.Exec(t, e.db, "UPDATE departure_stops SET scheduled_at = now() - interval '1 hour' WHERE departure_id = $1", e.deps[4])
		e.settle(p, StateSucceeded)
		e.check("réservation", e.status(b), "expired")
		e.check("remboursement", e.count(refundsOf, b), 1)
	})
}

func TestOfflineSales(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	dep := e.deps[0]
	testdb.Exec(t, e.db, "UPDATE departures SET agent_id = $1 WHERE id = $2", e.agent.ID, dep)

	sync := func(in booking.OnboardSaleInput, refusal string) booking.OnboardSaleResult {
		t.Helper()
		var res booking.OnboardSaleResult
		e.must(e.db.Tx(ctx, e.agent.Tenant(), func(tx pgx.Tx, q *store.Queries) error {
			d, err := q.GetDeparture(ctx, dep)
			if err != nil {
				return err
			}
			res, err = e.book.SyncOfflineSale(ctx, tx, q, booking.OnboardSeller{Principal: e.agent}, d, in, refusal)
			return err
		}))
		return res
	}
	zero := 0
	sale := func(id string) booking.OnboardSaleInput {
		return booking.OnboardSaleInput{ClientSaleID: id, BoardingSeq: &zero, AlightingSeq: 1, SoldAt: time.Now(),
			Passengers: []booking.OnboardPassenger{{}}, Offline: true, Collected: 5000}
	}

	e.check("vente valable", sync(sale("v1"), "").Result, "recorded")
	e.check("renvoi", sync(sale("v1"), "").Result, "duplicate")

	bad := sale("v2")
	bad.AlightingSeq = 99
	e.check("trajet refusé", sync(bad, "").Result, "issue")
	e.check("renvoi de l'anomalie", sync(bad, "").Result, "issue")
	e.check("vendeur remplacé", sync(sale("v3"), "plus contrôleur").Result, "issue")
	e.check("anomalies", e.count("SELECT count(*) FROM onboard_sale_issues WHERE departure_id = $1 AND amount = 5000", dep), 2)

	testdb.Exec(t, e.db, "UPDATE departures SET status = 'cancelled' WHERE id = $1", dep)
	e.check("départ annulé", sync(sale("v4"), "").Result, "issue")
}

func code(err error) int {
	var se huma.StatusError
	if errors.As(err, &se) {
		return se.GetStatus()
	}
	return 0
}
