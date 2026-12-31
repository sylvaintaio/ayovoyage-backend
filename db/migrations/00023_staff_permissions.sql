-- +goose Up
-- Droits du personnel réglables par la compagnie. Seuls les écarts avec les droits par défaut
-- (internal/auth/permissions.go) sont enregistrés : tables vides = droits d'origine.
SELECT set_config('app.scope', 'system', true);

CREATE TABLE role_permissions (
    company_id uuid NOT NULL REFERENCES companies(id),
    role       text NOT NULL CHECK (role IN ('agency_manager', 'cashier', 'boarding_agent', 'driver', 'parcel_agent', 'finance')),
    permission text NOT NULL,
    allowed    boolean NOT NULL,
    updated_by uuid REFERENCES staff_users(id),
    updated_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (company_id, role, permission)
);
ALTER TABLE role_permissions ENABLE ROW LEVEL SECURITY;
ALTER TABLE role_permissions FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON role_permissions USING (tenant_visible(company_id)) WITH CHECK (tenant_visible(company_id));

-- Exceptions propres à une personne : prioritaires sur celles de son rôle.
CREATE TABLE staff_permissions (
    company_id uuid NOT NULL REFERENCES companies(id),
    staff_id   uuid NOT NULL REFERENCES staff_users(id) ON DELETE CASCADE,
    permission text NOT NULL,
    allowed    boolean NOT NULL,
    updated_by uuid REFERENCES staff_users(id),
    updated_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (staff_id, permission)
);
CREATE INDEX staff_permissions_company_idx ON staff_permissions (company_id);
ALTER TABLE staff_permissions ENABLE ROW LEVEL SECURITY;
ALTER TABLE staff_permissions FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON staff_permissions USING (tenant_visible(company_id)) WITH CHECK (tenant_visible(company_id));

-- +goose Down
SELECT set_config('app.scope', 'system', true);
DROP TABLE staff_permissions;
DROP TABLE role_permissions;
