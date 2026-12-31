-- +goose Up
-- Arrêts en cours de route demandés par les voyageurs : descente ou montée hors des arrêts de la ligne.
ALTER TABLE departure_stop_visits DROP CONSTRAINT departure_stop_visits_reason_check;
ALTER TABLE departure_stop_visits ADD CONSTRAINT departure_stop_visits_reason_check
    CHECK (reason IN ('planned', 'police', 'breakdown', 'puncture', 'pause', 'dropoff', 'pickup', 'traffic', 'other'));

-- +goose Down
SELECT set_config('app.scope', 'system', true);
UPDATE departure_stop_visits SET reason = 'other' WHERE reason IN ('dropoff', 'pickup');
ALTER TABLE departure_stop_visits DROP CONSTRAINT departure_stop_visits_reason_check;
ALTER TABLE departure_stop_visits ADD CONSTRAINT departure_stop_visits_reason_check
    CHECK (reason IN ('planned', 'police', 'breakdown', 'puncture', 'pause', 'traffic', 'other'));
