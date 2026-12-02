-- 1400: the admin UI has no login (issue 0026; docs/design.md "Trust
-- boundary"). Drop the passkey and session tables from 0100 and the
-- WebAuthn user handle setting.
DROP INDEX IF EXISTS admin_sessions_expires;
DROP TABLE IF EXISTS admin_sessions;
DROP TABLE IF EXISTS passkeys;
DELETE FROM settings WHERE key = 'admin_webauthn_user_id';
