package main

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"

	"busvoyage/internal/auth"
	"busvoyage/internal/jobs"
	"busvoyage/internal/notify"
	"busvoyage/internal/seed"
	"busvoyage/internal/testdb"
)

type mailbox struct{ sent []notify.Email }

func (m *mailbox) SendEmail(_ context.Context, e notify.Email) error {
	m.sent = append(m.sent, e)
	return nil
}

type smsbox struct{ sent []string }

func (m *smsbox) SendSMS(_ context.Context, to, text string) error {
	if to == "" {
		return notify.ErrNoRecipient
	}
	m.sent = append(m.sent, text)
	return nil
}

// TestOnboardTicketLink : lien du billet vendu à bord (QR code du reçu), rattachement à un compte, e-mail.
func TestOnboardTicketLink(t *testing.T) {
	a := newAPI(t)
	agent := a.staff(seed.AgentEmail)
	device := testdb.One[uuid.UUID](t, a.db, "SELECT id FROM devices WHERE staff_id = $1", agent.ID).String()
	dep := a.departure("cotonou", 0)
	testdb.Exec(t, a.db, "UPDATE departures SET agent_id = $1, departure_at = now(), arrival_eta = now() + interval '7 hours' WHERE id = $2", agent.ID, dep)
	base := "/v1/agent/departures/" + dep.String()
	n := 0
	// Vente ; extra complète ou remplace les champs.
	sell := func(code, seats int, extra map[string]any) map[string]any {
		t.Helper()
		n++
		s := map[string]any{"client_sale_id": fmt.Sprintf("lien-%d", n), "boarding_seq": 0, "alighting_seq": 5, "sold_at": time.Now()}
		people := []map[string]any{}
		for range seats {
			people = append(people, map[string]any{"name": "Awa Secret"})
		}
		s["passengers"] = people
		for k, v := range extra {
			s[k] = v
		}
		l, _ := a.want(code, agent, "POST", base+"/sales", map[string]any{"sales": []any{s}}, device)["list"].([]any)
		if len(l) == 0 {
			return nil
		}
		return l[0].(map[string]any)
	}
	customer := func(email string) auth.Principal {
		return auth.Principal{Type: auth.SubjectCustomer, ID: testdb.One[uuid.UUID](t, a.db,
			"INSERT INTO customers (email, full_name, referral_code) VALUES ($1, 'Client', $2) RETURNING id", email, strings.ToUpper(uuid.NewString()[:8]))}
	}
	ada, bio := customer("ada@test.bj"), customer("bio@test.bj")
	page := func(code int, token string) map[string]any {
		t.Helper()
		return a.want(code, ada, "GET", "/v1/public/tickets/"+token, nil)
	}
	claim := func(code int, p auth.Principal, token string) map[string]any {
		t.Helper()
		return a.want(code, p, "POST", "/v1/bookings/claim", map[string]any{"ticket_token": token})
	}
	id := func(r map[string]any) string { return r["booking"].(map[string]any)["id"].(string) }

	// Le jeton du téléphone est gardé ; avant l'envoi de la vente, la page n'existe pas encore.
	token := strings.Repeat("ab", 16)
	page(404, token)
	r := sell(200, 3, map[string]any{"ticket_token": token})
	if r["ticket_token"] != token {
		t.Fatalf("jeton renvoyé : %v", r["ticket_token"])
	}
	p := page(200, token)
	if len(p["tickets"].([]any)) != 3 || p["claimable"] != true || p["status"] != "confirmed" || p["track_token"] == nil {
		t.Errorf("page du billet : %v", p)
	}
	raw, _ := json.Marshal(p)
	for _, private := range []string{"Secret", "phone", "email", "name\":\"Awa"} {
		if strings.Contains(string(raw), private) {
			t.Errorf("la page publique contient %q : %s", private, raw)
		}
	}
	a.want(200, ada, "GET", "/v1/public/trips/"+p["track_token"].(string), nil)
	sales := a.want(200, agent, "GET", base+"/onboard", nil)["sales"].([]any)
	if got := sales[len(sales)-1].(map[string]any)["ticket_token"]; got != token {
		t.Errorf("Ma caisse : jeton %v", got)
	}

	// Rattachement : le premier compte garde l'achat, renvoyer est sans effet, le personnel est refusé.
	if c := claim(200, ada, token); c["booking_id"] != id(r) {
		t.Errorf("rattachement : %v", c)
	}
	claim(200, ada, token)
	claim(409, bio, token)
	if code, _ := a.call(agent, "POST", "/v1/bookings/claim", map[string]any{"ticket_token": token}); code != 403 && code != 401 {
		t.Errorf("rattachement par le personnel : %d", code)
	}
	if page(200, token)["claimable"] != false {
		t.Error("achat déjà rattaché : encore proposé")
	}
	a.want(200, ada, "GET", "/v1/bookings/"+id(r), nil)
	a.want(404, bio, "GET", "/v1/bookings/"+id(r), nil)
	a.want(409, ada, "POST", "/v1/bookings/"+id(r)+"/cancel", map[string]any{}) // déjà monté : pas de remboursement

	// Ancienne application, jeton mal formé ou déjà pris : le serveur en crée un.
	for _, sent := range []string{"", "court", token} {
		r := sell(200, 1, map[string]any{"ticket_token": sent})
		if got, _ := r["ticket_token"].(string); len(got) != 32 || got == token {
			t.Errorf("jeton envoyé %q : %q", sent, got)
		}
	}

	// Téléphone donné à la vente : réservé à ce compte.
	r = sell(200, 1, map[string]any{"contact_phone": "+2290197112255"})
	claim(409, ada, r["ticket_token"].(string))

	// E-mail : compte existant retrouvé (majuscules sans importance), sinon créé ; adresse fausse refusée en direct.
	owner := func(r map[string]any) string {
		return testdb.One[string](t, a.db, "SELECT coalesce(c.email, c.phone) FROM bookings b JOIN customers c ON c.id = b.customer_id WHERE b.id = $1", id(r))
	}
	mailed := sell(200, 1, map[string]any{"contact_email": " Bio@Test.bj "})
	if got := owner(mailed); got != "bio@test.bj" {
		t.Errorf("compte de l'e-mail : %s", got)
	}
	if got := owner(sell(200, 1, map[string]any{"contact_email": "neuf@test.bj"})); got != "neuf@test.bj" {
		t.Errorf("compte créé : %s", got)
	}
	if got := owner(sell(200, 1, map[string]any{"contact_email": "autre@test.bj", "contact_phone": "+2290197112266"})); got != "+2290197112266" {
		t.Errorf("téléphone et e-mail inconnu : %s", got)
	}
	sell(422, 1, map[string]any{"contact_email": "pas-un-email"})

	// Sans réseau : un e-mail faux ne bloque pas une vente déjà encaissée ; vente impossible à placer expliquée.
	if r := sell(200, 1, map[string]any{"contact_email": "pas-un-email", "offline": true, "collected": 5000}); r["result"] != "recorded" {
		t.Errorf("vente sans réseau, e-mail faux : %v", r)
	}
	lost := strings.Repeat("cd", 16)
	if r := sell(200, 1, map[string]any{"alighting_seq": 99, "offline": true, "collected": 5000, "ticket_token": lost}); r["result"] != "issue" {
		t.Errorf("vente impossible : %v", r)
	}
	page(409, lost)
	claim(409, ada, lost)

	// Mobile Money : page visible dès la vente, rattachement seulement après le paiement.
	momo := sell(200, 1, map[string]any{"payment": "online"})["ticket_token"].(string)
	if p := page(200, momo); p["status"] != "pending" || p["claimable"] != false || len(p["tickets"].([]any)) != 0 {
		t.Errorf("paiement attendu : %v", p)
	}
	claim(409, ada, momo)

	// Messages : lien public du billet (le voyageur n'a pas forcément de compte).
	mails, sms := &mailbox{}, &smsbox{}
	w := &notify.BookingConfirmedWorker{N: &notify.Notifier{DB: a.db, Email: mails, SMS: sms, WebURL: "https://site.test"}}
	work := func(booking string) {
		t.Helper()
		if err := w.Work(context.Background(), &river.Job[jobs.BookingConfirmedArgs]{Args: jobs.BookingConfirmedArgs{BookingID: uuid.MustParse(booking)}}); err != nil {
			t.Fatal(err)
		}
	}
	work(id(mailed))
	if link := "https://site.test/billet/" + mailed["ticket_token"].(string); len(mails.sent) != 1 || mails.sent[0].To != "bio@test.bj" || !strings.Contains(mails.sent[0].Text, link) {
		t.Errorf("e-mail du billet : %+v", mails.sent)
	}
	if m := mails.sent[0]; strings.Contains(m.Text+m.HTML, "30 minutes") || !strings.Contains(m.HTML, "Votre billet acheté à bord") {
		t.Errorf("e-mail d'un voyageur déjà à bord : %s", m.Text)
	}
	work(id(r))
	if len(sms.sent) != 1 || !strings.Contains(sms.sent[0], "/billet/"+r["ticket_token"].(string)) || len(mails.sent) != 1 {
		t.Errorf("SMS du billet : %v", sms.sent)
	}

	// Voyage terminé : plus de suivi, puis lien éteint après 30 jours.
	testdb.Exec(t, a.db, "UPDATE departures SET departure_at = now() - interval '10 days', arrival_eta = now() - interval '9 days' WHERE id = $1", dep)
	if p := page(200, token); p["track_token"] != nil {
		t.Error("suivi encore proposé après le voyage")
	}
	testdb.Exec(t, a.db, "UPDATE departures SET departure_at = now() - interval '32 days', arrival_eta = now() - interval '31 days' WHERE id = $1", dep)
	page(410, token)
}
