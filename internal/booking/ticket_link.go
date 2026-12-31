package booking

import (
	"context"
	"net/mail"
	"regexp"
	"strings"

	"github.com/google/uuid"

	"busvoyage/internal/platform/database"
	"busvoyage/internal/platform/refgen"
	"busvoyage/internal/store"
)

var ticketToken = regexp.MustCompile(`^[0-9a-f]{32}$`)

// newTicketToken : jeton du lien du billet, tiré au hasard (impossible à deviner).
func newTicketToken() string { return strings.ReplaceAll(uuid.NewString(), "-", "") }

// ticketTokenFor : jeton créé par le téléphone (son QR code est déjà affiché), sinon nouveau
// (ancienne application, jeton mal formé ou déjà pris).
func ticketTokenFor(ctx context.Context, q *store.Queries, sent string) (string, error) {
	if !ticketToken.MatchString(sent) {
		return newTicketToken(), nil
	}
	if _, err := q.GetBookingByShareToken(ctx, &sent); err == nil {
		return newTicketToken(), nil
	} else if !database.IsNotFound(err) {
		return "", err
	}
	return sent, nil
}

// cleanEmail : adresse en minuscules ; vide si elle n'est pas valable.
func cleanEmail(raw string) string {
	e := strings.ToLower(strings.TrimSpace(raw))
	addr, err := mail.ParseAddress(e)
	if err != nil || addr.Address != e || !strings.Contains(e[strings.LastIndex(e, "@")+1:], ".") {
		return ""
	}
	return e
}

// customerByEmail : compte à qui rattacher une vente à bord d'après l'e-mail saisi. Compte existant d'abord ;
// sans numéro de téléphone pour l'identifier, le compte est créé (le voyageur s'y connectera avec cet e-mail).
func customerByEmail(ctx context.Context, q *store.Queries, email string, hasPhone bool) (*uuid.UUID, error) {
	c, err := q.GetCustomerByEmail(ctx, email)
	if err == nil {
		return &c.ID, nil
	}
	if !database.IsNotFound(err) || hasPhone {
		if database.IsNotFound(err) {
			err = nil
		}
		return nil, err
	}
	created, err := q.UpsertCustomerByEmail(ctx, store.UpsertCustomerByEmailParams{Email: email, ReferralCode: refgen.Referral()})
	if err != nil {
		return nil, err
	}
	return &created.ID, nil
}
