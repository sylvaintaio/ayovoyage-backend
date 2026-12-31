-- name: ListReviewCandidates :many
-- Réservations à inviter : départ arrivé depuis au moins 2 h (moins de 14 jours),
-- au moins un passager embarqué, pas encore d'invitation.
SELECT b.id, b.company_id, b.contact_name, b.contact_phone, b.contact_email, b.customer_id,
       oc.name AS origin_city, dc.name AS destination_city, d.departure_at, co.name AS company_name
FROM bookings b
JOIN departures d ON d.id = b.departure_id
JOIN departure_stops bst ON bst.departure_id = b.departure_id AND bst.seq = b.boarding_seq
JOIN stop_points bsp ON bsp.id = bst.stop_point_id
JOIN cities oc ON oc.id = bsp.city_id
JOIN departure_stops alt ON alt.departure_id = b.departure_id AND alt.seq = b.alighting_seq
JOIN stop_points asp ON asp.id = alt.stop_point_id
JOIN cities dc ON dc.id = asp.city_id
JOIN companies co ON co.id = b.company_id
WHERE b.status = 'confirmed'
  AND d.status = 'arrived' AND d.updated_at <= now() - interval '2 hours'
  AND d.departure_at > now() - interval '14 days'
  AND EXISTS (SELECT 1 FROM tickets t WHERE t.booking_id = b.id AND t.status = 'used')
  AND NOT EXISTS (SELECT 1 FROM review_invitations ri WHERE ri.booking_id = b.id)
  AND NOT EXISTS (SELECT 1 FROM reviews rv WHERE rv.booking_id = b.id)
ORDER BY d.departure_at
LIMIT 300;

-- name: InsertReviewInvitation :one
INSERT INTO review_invitations (company_id, booking_id, token_hash, expires_at)
VALUES (@company_id, @booking_id, @token_hash, @expires_at)
ON CONFLICT (booking_id) DO NOTHING
RETURNING *;

-- name: GetReviewInvitation :one
SELECT * FROM review_invitations WHERE token_hash = $1;

-- name: GetReviewTrip :one
-- Voyage à noter. origin_agency_id : agence de montée du voyageur (avis rattaché à cette agence).
-- arrived : le car a atteint l'arrêt de descente du voyageur (ou le terminus).
SELECT b.id AS booking_id, b.company_id, b.reference, b.status, b.contact_name, b.customer_id, b.departure_id, d.route_id,
       d.driver_id, d.agent_id AS controller_id,
       COALESCE(bsp.agency_id, r.origin_agency_id)::uuid AS origin_agency_id,
       bst.scheduled_at AS departure_at, alt.scheduled_at AS arrival_at,
       oc.name AS origin_city, dc.name AS destination_city, co.name AS company_name,
       EXISTS (SELECT 1 FROM tickets t WHERE t.booking_id = b.id AND t.status = 'used') AS boarded,
       (d.status = 'arrived' OR EXISTS (SELECT 1 FROM departure_stop_visits v
                                        WHERE v.departure_id = d.id AND v.seq >= b.alighting_seq))::boolean AS arrived,
       EXISTS (SELECT 1 FROM reviews rv WHERE rv.booking_id = b.id) AS reviewed
FROM bookings b
JOIN departures d ON d.id = b.departure_id
JOIN routes r ON r.id = d.route_id
JOIN departure_stops bst ON bst.departure_id = b.departure_id AND bst.seq = b.boarding_seq
JOIN stop_points bsp ON bsp.id = bst.stop_point_id
JOIN cities oc ON oc.id = bsp.city_id
JOIN departure_stops alt ON alt.departure_id = b.departure_id AND alt.seq = b.alighting_seq
JOIN stop_points asp ON asp.id = alt.stop_point_id
JOIN cities dc ON dc.id = asp.city_id
JOIN companies co ON co.id = b.company_id
WHERE b.id = $1;

-- name: MarkReviewInvitationUsed :exec
UPDATE review_invitations SET used_at = now() WHERE booking_id = $1 AND used_at IS NULL;

-- name: InsertReview :one
INSERT INTO reviews (company_id, booking_id, departure_id, route_id, agency_id, customer_id, rating, punctuality,
                     comfort, staff, cleanliness, comment, display_name, city, publish_consent,
                     driver_id, driver_rating, controller_id, controller_rating, crew_comment)
VALUES (@company_id, @booking_id, @departure_id, @route_id, @agency_id, sqlc.narg(customer_id), @rating,
        sqlc.narg(punctuality), sqlc.narg(comfort), sqlc.narg(staff), sqlc.narg(cleanliness), @comment,
        @display_name, @city, @publish_consent,
        sqlc.narg(driver_id), sqlc.narg(driver_rating), sqlc.narg(controller_id), sqlc.narg(controller_rating), @crew_comment)
RETURNING *;

-- name: SetReviewIncident :exec
UPDATE reviews SET incident_id = @incident_id WHERE id = @id;

-- name: GetReview :one
SELECT * FROM reviews WHERE id = $1;

-- name: ListReviews :many
SELECT rv.*, b.reference, r.name AS route_name, d.departure_at, i.reference AS incident_reference,
       COALESCE(sd.full_name, '')::text AS driver_name, COALESCE(sc.full_name, '')::text AS controller_name
FROM reviews rv
JOIN bookings b ON b.id = rv.booking_id
JOIN routes r ON r.id = rv.route_id
JOIN departures d ON d.id = rv.departure_id
LEFT JOIN incidents i ON i.id = rv.incident_id
LEFT JOIN staff_users sd ON sd.id = rv.driver_id
LEFT JOIN staff_users sc ON sc.id = rv.controller_id
WHERE rv.company_id = @company_id
  AND (sqlc.narg('status')::text IS NULL OR rv.status = sqlc.narg('status')::text)
  AND (sqlc.narg('max_rating')::int IS NULL OR rv.rating <= sqlc.narg('max_rating')::int)
ORDER BY rv.created_at DESC
LIMIT @lim OFFSET @off;

-- name: ReviewStats :one
SELECT count(*)::int AS total,
       coalesce(avg(rating), 0)::float8 AS average,
       count(*) FILTER (WHERE rating >= 4)::int AS positive,
       count(*) FILTER (WHERE rating <= 2)::int AS negative,
       count(*) FILTER (WHERE status = 'pending')::int AS to_moderate,
       count(*) FILTER (WHERE reply <> '')::int AS replied,
       coalesce(avg(punctuality), 0)::float8 AS punctuality,
       coalesce(avg(comfort), 0)::float8 AS comfort,
       coalesce(avg(coalesce(staff, (driver_rating + controller_rating) / 2.0, driver_rating, controller_rating)), 0)::float8 AS staff,
       coalesce(avg(cleanliness), 0)::float8 AS cleanliness
FROM reviews
WHERE company_id = @company_id AND created_at >= @since;

-- name: CrewRatings :many
-- Notes du chauffeur et du contrôleur, par personne : les moins bien notés d'abord.
SELECT s.id AS staff_id, s.full_name, x.role::text AS role, count(*)::int AS total, avg(x.rating)::float8 AS average,
       count(*) FILTER (WHERE x.rating <= 2)::int AS negative
FROM (
    SELECT a.driver_id AS staff_id, 'driver' AS role, a.driver_rating AS rating FROM reviews a
    WHERE a.company_id = @company_id AND a.created_at >= @since AND a.driver_id IS NOT NULL AND a.driver_rating IS NOT NULL
    UNION ALL
    SELECT c.controller_id, 'controller', c.controller_rating FROM reviews c
    WHERE c.company_id = @company_id AND c.created_at >= @since AND c.controller_id IS NOT NULL AND c.controller_rating IS NOT NULL
) x
JOIN staff_users s ON s.id = x.staff_id
GROUP BY s.id, s.full_name, x.role
ORDER BY average, total DESC, s.full_name;

-- name: ModerateReview :one
UPDATE reviews SET
    status = @status, hidden_reason = @hidden_reason, moderated_by = @staff_id, moderated_at = now(),
    reply = @reply,
    replied_by = CASE WHEN @reply::text <> '' AND @reply::text <> reply THEN @staff_id ELSE replied_by END,
    replied_at = CASE WHEN @reply::text <> '' AND @reply::text <> reply THEN now() ELSE replied_at END
WHERE id = @id AND company_id = @company_id
RETURNING *;

-- name: ListPublishedReviews :many
-- Avis publiés pour le site : les mieux notés d'abord, puis les plus récents.
SELECT rv.id, rv.rating, rv.comment, rv.display_name, rv.city, rv.reply, rv.created_at,
       oc.name AS origin_city, dc.name AS destination_city, co.name AS company_name
FROM reviews rv
JOIN route_terminals rt ON rt.route_id = rv.route_id
JOIN cities oc ON oc.id = rt.origin_city_id
JOIN cities dc ON dc.id = rt.destination_city_id
JOIN companies co ON co.id = rv.company_id
WHERE rv.status = 'published' AND co.status = 'active'
  AND (sqlc.narg('route_id')::uuid IS NULL OR rv.route_id = sqlc.narg('route_id')::uuid)
  AND (sqlc.narg('agency_id')::uuid IS NULL OR rv.agency_id = sqlc.narg('agency_id')::uuid)
  AND rv.comment <> ''
ORDER BY rv.rating DESC, rv.created_at DESC
LIMIT @lim;

-- name: PublishedReviewSummary :one
SELECT count(*)::int AS total, coalesce(avg(rating), 0)::float8 AS average
FROM reviews rv
JOIN companies co ON co.id = rv.company_id
WHERE rv.status = 'published' AND co.status = 'active'
  AND (sqlc.narg('route_id')::uuid IS NULL OR rv.route_id = sqlc.narg('route_id')::uuid)
  AND (sqlc.narg('agency_id')::uuid IS NULL OR rv.agency_id = sqlc.narg('agency_id')::uuid);
