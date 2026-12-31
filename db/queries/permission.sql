-- ============================ Droits du personnel ============================

-- name: ListRolePermissions :many
SELECT * FROM role_permissions WHERE company_id = $1 ORDER BY role, permission;

-- name: ListStaffPermissions :many
SELECT * FROM staff_permissions WHERE company_id = @company_id AND staff_id = @staff_id ORDER BY permission;

-- name: ListEffectiveOverrides :many
-- Écarts du rôle, puis écarts de la personne (appliqués ensuite : ils l'emportent).
SELECT permission, allowed, 0 AS rank FROM role_permissions WHERE role_permissions.company_id = @company_id AND role = @role
UNION ALL
SELECT permission, allowed, 1 AS rank FROM staff_permissions WHERE staff_permissions.company_id = @company_id AND staff_id = @staff_id
ORDER BY rank;

-- name: DeleteRolePermissions :exec
DELETE FROM role_permissions WHERE company_id = @company_id AND role = @role;

-- name: InsertRolePermission :exec
INSERT INTO role_permissions (company_id, role, permission, allowed, updated_by)
VALUES (@company_id, @role, @permission, @allowed, @updated_by);

-- name: DeleteStaffPermissions :exec
DELETE FROM staff_permissions WHERE company_id = @company_id AND staff_id = @staff_id;

-- name: InsertStaffPermission :exec
INSERT INTO staff_permissions (company_id, staff_id, permission, allowed, updated_by)
VALUES (@company_id, @staff_id, @permission, @allowed, @updated_by);
