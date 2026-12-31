-- +goose Up
-- Paiements sûrs : aucun encaissement perdu, aucun double paiement gardé.
SELECT set_config('app.scope', 'system', true);

-- Dernière vérification auprès du fournisseur (rattrapage des notifications perdues).
ALTER TABLE payments ADD COLUMN checked_at timestamptz;
CREATE INDEX payments_pending_idx ON payments (created_at) WHERE status = 'pending' AND provider_reference IS NOT NULL;

-- Paiement en trop (réservation déjà réglée) : remboursé sans toucher à la réservation, une seule fois.
ALTER TABLE refunds ADD COLUMN duplicate boolean NOT NULL DEFAULT false;
CREATE UNIQUE INDEX refunds_duplicate_payment_uq ON refunds (payment_id) WHERE duplicate;

-- Caisse de bord : des ventes faites sans réseau peuvent arriver après la remise ;
-- une remise complémentaire est alors possible.
ALTER TABLE onboard_cash_handovers DROP CONSTRAINT onboard_cash_handovers_departure_id_key;
CREATE INDEX onboard_cash_handovers_departure_idx ON onboard_cash_handovers (departure_id, received_at);

-- +goose Down
SELECT set_config('app.scope', 'system', true);
DROP INDEX onboard_cash_handovers_departure_idx;
ALTER TABLE onboard_cash_handovers ADD CONSTRAINT onboard_cash_handovers_departure_id_key UNIQUE (departure_id);
DROP INDEX refunds_duplicate_payment_uq;
ALTER TABLE refunds DROP COLUMN duplicate;
DROP INDEX payments_pending_idx;
ALTER TABLE payments DROP COLUMN checked_at;
