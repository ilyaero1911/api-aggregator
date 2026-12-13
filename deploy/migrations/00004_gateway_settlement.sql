-- +goose Up
ALTER TABLE neurogateway.generations ADD COLUMN external_id text;
ALTER TABLE neurogateway.generations ADD COLUMN response_body bytea;
ALTER TABLE neurogateway.generations ADD COLUMN response_stream boolean NOT NULL DEFAULT false;
CREATE UNIQUE INDEX generation_external_identity ON neurogateway.generations(tenant_id,external_id) WHERE external_id IS NOT NULL;
ALTER TABLE neurogateway.holds ADD COLUMN lease_id uuid NOT NULL DEFAULT gen_random_uuid();

-- Consumer receipts survive relay/consumer restarts. There is deliberately no
-- FK to the outbox row: publishing holds that row locked until acknowledgement.
CREATE TABLE neurogateway.usage_receipts (
 tenant_id uuid NOT NULL REFERENCES neurogateway.tenants(id),
 event_id uuid NOT NULL,
 consumer text NOT NULL CHECK(consumer<>''),
 payload_sha256 text NOT NULL,
 created_at timestamptz NOT NULL DEFAULT now(),
 PRIMARY KEY(tenant_id,event_id,consumer)
);
ALTER TABLE neurogateway.usage_receipts ENABLE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON neurogateway.usage_receipts
 USING(tenant_id=nullif(current_setting('app.tenant_id',true),'')::uuid)
 WITH CHECK(tenant_id=nullif(current_setting('app.tenant_id',true),'')::uuid);
CREATE TRIGGER immutable BEFORE UPDATE OR DELETE ON neurogateway.usage_receipts
 FOR EACH ROW EXECUTE FUNCTION neurogateway.reject_mutation();

-- +goose Down
DROP TABLE neurogateway.usage_receipts;
ALTER TABLE neurogateway.holds DROP COLUMN lease_id;
DROP INDEX neurogateway.generation_external_identity;
ALTER TABLE neurogateway.generations DROP COLUMN response_stream;
ALTER TABLE neurogateway.generations DROP COLUMN response_body;
ALTER TABLE neurogateway.generations DROP COLUMN external_id;
