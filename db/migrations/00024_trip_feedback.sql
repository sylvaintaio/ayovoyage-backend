-- +goose Up
-- Suivi public d'un départ (lien partageable, sans compte) ; note du chauffeur et du contrôleur.
SELECT set_config('app.scope', 'system', true);

-- Jeton impossible à deviner, un par départ : le lien ne montre que l'avancement du car.
ALTER TABLE departures ADD COLUMN track_token text NOT NULL DEFAULT replace(gen_random_uuid()::text, '-', '');
CREATE UNIQUE INDEX departures_track_token_uq ON departures (track_token);

-- Chauffeur et contrôleur du voyage au moment de l'avis (l'équipage du départ peut changer ensuite).
-- crew_comment : remarque sur l'équipage, réservée à la compagnie, jamais publiée.
ALTER TABLE reviews
    ADD COLUMN driver_id uuid REFERENCES staff_users(id),
    ADD COLUMN driver_rating smallint CHECK (driver_rating BETWEEN 1 AND 5),
    ADD COLUMN controller_id uuid REFERENCES staff_users(id),
    ADD COLUMN controller_rating smallint CHECK (controller_rating BETWEEN 1 AND 5),
    ADD COLUMN crew_comment text NOT NULL DEFAULT '' CHECK (length(crew_comment) <= 1000);

-- +goose Down
SELECT set_config('app.scope', 'system', true);
ALTER TABLE reviews
    DROP COLUMN crew_comment,
    DROP COLUMN controller_rating,
    DROP COLUMN controller_id,
    DROP COLUMN driver_rating,
    DROP COLUMN driver_id;
ALTER TABLE departures DROP COLUMN track_token;
