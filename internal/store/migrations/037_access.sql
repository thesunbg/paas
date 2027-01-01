-- Access that must end when its reason does.

-- Bumped when someone loses access to a team: open DB studio sessions of the team end.
ALTER TABLE teams ADD COLUMN access_epoch BIGINT NOT NULL DEFAULT 0;

CREATE FUNCTION bump_team_access() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    UPDATE teams SET access_epoch = access_epoch + 1 WHERE id = OLD.team_id;
    RETURN NULL;
END $$;
CREATE TRIGGER memberships_removed AFTER DELETE ON memberships FOR EACH ROW EXECUTE FUNCTION bump_team_access();
CREATE TRIGGER memberships_role AFTER UPDATE OF role ON memberships FOR EACH ROW WHEN (OLD.role IS DISTINCT FROM NEW.role) EXECUTE FUNCTION bump_team_access();

-- Administrators have access to every team.
CREATE FUNCTION bump_all_access() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    UPDATE teams SET access_epoch = access_epoch + 1;
    RETURN NULL;
END $$;
CREATE TRIGGER admin_demoted AFTER UPDATE OF is_admin ON users FOR EACH ROW WHEN (OLD.is_admin AND NOT NEW.is_admin) EXECUTE FUNCTION bump_all_access();
CREATE TRIGGER admin_deleted AFTER DELETE ON users FOR EACH ROW WHEN (OLD.is_admin) EXECUTE FUNCTION bump_all_access();

-- A WireGuard key belongs to one node. Of duplicates, the first node keeps it.
UPDATE nodes n SET wg_public_key = '' WHERE wg_public_key <> '' AND EXISTS (
    SELECT 1 FROM nodes o WHERE o.wg_public_key = n.wg_public_key AND (o.created_at, o.id) < (n.created_at, n.id));
CREATE UNIQUE INDEX nodes_wg_public_key ON nodes (wg_public_key) WHERE wg_public_key <> '';

-- How a session was opened: it ends when that way in is taken away.
ALTER TABLE sessions ADD COLUMN method TEXT NOT NULL DEFAULT '';   -- '' password, github, oidc
ALTER TABLE sessions ADD COLUMN provider_id UUID REFERENCES oidc_providers(id) ON DELETE CASCADE;

-- Set once the holder disconnected GitHub: it is not connected again by email alone.
ALTER TABLE users ADD COLUMN github_unlinked BOOLEAN NOT NULL DEFAULT false;

-- Whether a provider enforces MFA is for the administrator to say.
ALTER TABLE oidc_providers ALTER COLUMN skip_totp SET DEFAULT false;
