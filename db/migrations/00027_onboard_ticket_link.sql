-- +goose Up
-- Vente à bord : lien du billet (QR code du reçu, partage), créé par le téléphone du contrôleur, même sans réseau.
ALTER TABLE bookings ADD COLUMN share_token text;
CREATE UNIQUE INDEX bookings_share_token_uq ON bookings (share_token) WHERE share_token IS NOT NULL;
-- Vente sans réseau qui n'a pas pu être placée : la page du billet l'explique au voyageur.
CREATE INDEX onboard_sale_issues_ticket_idx ON onboard_sale_issues ((payload ->> 'ticket_token'));

-- +goose Down
DROP INDEX onboard_sale_issues_ticket_idx;
DROP INDEX bookings_share_token_uq;
ALTER TABLE bookings DROP COLUMN share_token;
