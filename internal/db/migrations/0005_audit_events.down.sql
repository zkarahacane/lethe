-- 0005_audit_events.down.sql — drop the audit store and org/user status columns.

ALTER TABLE users DROP COLUMN IF EXISTS status;
ALTER TABLE tenants DROP COLUMN IF EXISTS status;
DROP INDEX IF EXISTS audit_events_tenant_created_idx;
DROP TABLE IF EXISTS audit_events;
