-- +goose Up
-- Heure de départ annoncée d'un arrêt en cours (pause) : affichée aux voyageurs, rappel 5 min avant.
ALTER TABLE departure_stop_visits ADD COLUMN planned_departure_at timestamptz;

-- +goose Down
ALTER TABLE departure_stop_visits DROP COLUMN planned_departure_at;
