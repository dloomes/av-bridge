-- Adapter library: each customer's list of enabled adapters (the device
-- protocols in internal/adapters/catalogue.go plus the cloud integrations
-- poly_lens and neat_pulse). Only Involve switches them on or off.
--
-- The table is an allowlist: a row means "enabled". An adapter added in a
-- later release has no rows, so it starts off for every customer, and a
-- customer created after this migration starts with an empty library.
--
-- Seed: every customer that exists now gets every adapter that exists now,
-- so nothing disappears on upgrade. The ids are listed here (a migration
-- can't read Go code); internal/adapterlib's TestMigrationSeedMatchesCatalogue
-- checks the list between the seed:begin and seed:end markers matches the
-- catalogue and integrations of this commit. Don't edit the list later:
-- new adapters must start off.
--
-- The test-only fake adapter is seeded only for customers that already have
-- fake devices, so they keep working; nobody else gets it.

-- Don't queue behind a long transaction on customers or devices on deploy.
SET LOCAL lock_timeout = '5s';

CREATE TABLE IF NOT EXISTS customer_adapters (
    customer_id uuid NOT NULL REFERENCES customers(id) ON DELETE CASCADE,
    adapter_id  text NOT NULL CHECK (adapter_id ~ '^[a-z][a-z0-9_]*$'),
    enabled_at  timestamptz NOT NULL DEFAULT now(),
    -- Email of the Involve user who switched it on; NULL for the seed.
    enabled_by  text,
    PRIMARY KEY (customer_id, adapter_id)
);

-- customers and devices have FORCE ROW LEVEL SECURITY and the migration
-- role (the RDS master) doesn't bypass it, so reading every customer and
-- device needs FORCE lifted inside this transaction (as 0068). It is back
-- on before commit.
ALTER TABLE customers NO FORCE ROW LEVEL SECURITY;
ALTER TABLE devices NO FORCE ROW LEVEL SECURITY;

INSERT INTO customer_adapters (customer_id, adapter_id)
SELECT c.id, a.id
  FROM customers c
 CROSS JOIN unnest(ARRAY[
    -- seed:begin
    'aten_pdu', 'mtr_windows', 'netgear_m4250', 'aurora_rxt', 'aurora_vpx',
    'aurora_dido', 'crestron', 'poly_videoos', 'poly_tc', 'cisco_roomos',
    'cisco_tc', 'philips_sicp', 'nec_projector', 'sony_bravia', 'tesira',
    'visca_over_ip', 'rest', 'websocket', 'telnet', 'serial', 'ping',
    'poly_lens', 'neat_pulse'
    -- seed:end
 ]::text[]) AS a(id)
ON CONFLICT DO NOTHING;

INSERT INTO customer_adapters (customer_id, adapter_id)
SELECT DISTINCT d.customer_id, 'fake'
  FROM devices d
 WHERE d.protocol = 'fake' AND d.deleted_at IS NULL
ON CONFLICT DO NOTHING;

ALTER TABLE devices FORCE ROW LEVEL SECURITY;
ALTER TABLE customers FORCE ROW LEVEL SECURITY;

-- Tenant isolation, as every tenant table. Customers read their own library;
-- the API lets only Involve users write it.
ALTER TABLE customer_adapters ENABLE ROW LEVEL SECURITY;
ALTER TABLE customer_adapters FORCE  ROW LEVEL SECURITY;

GRANT SELECT, INSERT, UPDATE, DELETE ON customer_adapters TO app_tenant, app_admin;

DROP POLICY IF EXISTS tenant_isolation ON customer_adapters;
CREATE POLICY tenant_isolation ON customer_adapters
    USING       (customer_id = current_setting('app.current_customer', true)::uuid)
    WITH CHECK  (customer_id = current_setting('app.current_customer', true)::uuid);

-- A change to the library changes what the customer's Collectors may run:
-- bump their config version and wake them so they pull the new list now.
CREATE OR REPLACE FUNCTION customer_adapters_bump_collectors() RETURNS trigger AS $$
DECLARE
    cid uuid;
    col uuid;
BEGIN
    IF TG_OP = 'DELETE' THEN
        cid := OLD.customer_id;
    ELSE
        cid := NEW.customer_id;
    END IF;
    FOR col IN
        UPDATE collectors SET config_version = config_version + 1
         WHERE customer_id = cid RETURNING id
    LOOP
        PERFORM pg_notify('cmd_pending', col::text);
    END LOOP;
    RETURN NULL;
END;
$$ LANGUAGE plpgsql;

DROP TRIGGER IF EXISTS customer_adapters_bump ON customer_adapters;
CREATE TRIGGER customer_adapters_bump
    AFTER INSERT OR DELETE ON customer_adapters
    FOR EACH ROW EXECUTE FUNCTION customer_adapters_bump_collectors();
