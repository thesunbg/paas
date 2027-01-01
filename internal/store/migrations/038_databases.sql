-- Public ports that a database gave back, however it did (access turned off, database, project or
-- team deleted). Clients keep connecting to an old port with their password, so it is not given to
-- another team for a while (server/dbaas.go). team_id is NULL when the project went first.
CREATE TABLE released_public_ports (
    port        INT PRIMARY KEY,
    database_id UUID NOT NULL,
    team_id     UUID,
    released_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE FUNCTION remember_public_port() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    INSERT INTO released_public_ports (port, database_id, team_id)
        VALUES ((OLD.options->>'public_port')::int, OLD.id, (SELECT team_id FROM projects WHERE id = OLD.project_id))
        ON CONFLICT (port) DO UPDATE SET database_id = EXCLUDED.database_id, team_id = EXCLUDED.team_id, released_at = now();
    RETURN NULL;
END $$;
CREATE TRIGGER public_port_changed AFTER UPDATE OF options ON databases FOR EACH ROW
    WHEN (COALESCE((OLD.options->>'public_port')::int, 0) <> 0 AND OLD.options->'public_port' IS DISTINCT FROM NEW.options->'public_port')
    EXECUTE FUNCTION remember_public_port();
CREATE TRIGGER public_port_deleted AFTER DELETE ON databases FOR EACH ROW
    WHEN (COALESCE((OLD.options->>'public_port')::int, 0) <> 0)
    EXECUTE FUNCTION remember_public_port();

-- A port leads to a whole server, so a database on a shared server has none.
UPDATE databases SET options = options - 'public_port' - 'allowed_cidrs', options_version = options_version + 1
    WHERE mode = 'shared' AND options ? 'public_port';
