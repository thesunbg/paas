package databases

import (
	"fmt"
	"strings"
)

// Read-only mode, for a database over its storage quota or about to move. On a
// shared server it holds against the tenant: it consists of what only the
// superuser can set and unset. Reading and deleting stay possible, so a database
// comes back under its quota by itself. On a dedicated server the tenant is the
// administrator and could undo anything: there it is a setting that well-behaved
// clients respect.
//
// Turning it on is meant to be repeated (every sample while over quota): where
// it is complete already nothing happens and no session is closed.

// SetReadOnly turns writes off (or back on) for the database.
func SetReadOnly(engine string, shared bool, c Credentials, on bool) (Command, error) {
	switch engine {
	case Postgres:
		if shared {
			return pgSetReadOnly(c, on), nil
		}
		sql := fmt.Sprintf("ALTER DATABASE %s RESET default_transaction_read_only;\n", quoteIdent(c.DBName))
		if on {
			sql = fmt.Sprintf(`SELECT NOT EXISTS (SELECT FROM pg_db_role_setting s JOIN pg_database d ON d.oid = s.setdatabase
  WHERE d.datname = %[2]s AND s.setrole = 0 AND 'default_transaction_read_only=on' = ANY (s.setconfig)) AS todo \gset
\if :todo
ALTER DATABASE %[1]s SET default_transaction_read_only = on;
SELECT count(pg_terminate_backend(pid)) FROM pg_stat_activity WHERE datname = %[2]s AND pid <> pg_backend_pid();
\endif
`, quoteIdent(c.DBName), quoteLit(c.DBName))
		}
		return Command{Cmd: []string{"psql", "-v", "ON_ERROR_STOP=1", "-U", c.Username, "-d", "postgres"}, Env: []string{pgAdminEnv}, Stdin: sql}, nil
	case MySQL, MariaDB:
		return mySetReadOnly(myFamilies[engine], c, on), nil
	}
	return Command{}, fmt.Errorf("read-only mode is not supported for %s", engine)
}

// pgAdminInDB replaces pgAdminEnv where the superuser changes a tenant's database
// from the inside: the defaults the tenant can give its database (ALTER DATABASE
// ... SET) must not stop that session either.
const pgAdminInDB = pgAdminEnv + " -c role=none -c statement_timeout=0 -c lock_timeout=10s -c idle_session_timeout=0" +
	" -c idle_in_transaction_session_timeout=0 -c default_transaction_read_only=off -c standard_conforming_strings=on"

// Large objects have no table a trigger could sit on: the functions that write them.
const pgLargeObjectWriters = "'lo_creat','lo_create','lo_from_bytea','lo_put','lowrite','lo_truncate','lo_truncate64'"

// pgSetReadOnly: a statement trigger on every table refuses INSERT and UPDATE, and
// an event trigger refuses the commands that would remove it or make new tables.
// Triggers rather than privileges, because an owner grants itself what it lacks,
// foreign keys need the UPDATE privilege to check a DELETE, and dropping them
// restores exactly what was there.
//
// pg_dump must not see any of it, or a backup taken meanwhile could not be
// restored: the functions live in pg_catalog, the event trigger belongs to the
// plpgsql extension and the table triggers are marked internal.
func pgSetReadOnly(c Credentials, on bool) Command {
	// Databases frozen by older versions carry default_transaction_read_only.
	// transaction_timeout (17+) cannot be overridden by a client that may talk to 14.
	sql := `SELECT format('ALTER DATABASE %I RESET %I;', d.datname, split_part(x, '=', 1)) FROM pg_db_role_setting s
  JOIN pg_database d ON d.oid = s.setdatabase CROSS JOIN unnest(s.setconfig) x
  WHERE d.datname = @DBLIT@ AND s.setrole = 0 AND split_part(x, '=', 1) IN ('default_transaction_read_only', 'transaction_timeout') \gexec
`
	if on {
		// The logins are closed while the triggers are made, or a session could hold a
		// lock that keeps one from being created.
		sql += `\c @DB@
SELECT NOT EXISTS (SELECT FROM pg_event_trigger WHERE evtname = 'paas_read_only' AND evtenabled <> 'D')
  OR EXISTS (SELECT FROM pg_class t WHERE @TABLES@ AND t.oid NOT IN (SELECT tgrelid FROM pg_trigger WHERE tgfoid = to_regproc('pg_catalog.paas_refuse_write'))) AS todo \gset
\if :todo
\c postgres
SELECT format('ALTER ROLE %I NOLOGIN;', r.rolname) FROM pg_roles r WHERE @LOGINS@ \gexec
ALTER DATABASE @DB@ CONNECTION LIMIT 0;
SELECT count(pg_terminate_backend(a.pid)) FROM pg_stat_activity a JOIN pg_roles r ON r.oid = a.usesysid WHERE NOT r.rolsuper AND (a.datname = @DBLIT@ OR @LOGINS@);
\c @DB@
CREATE OR REPLACE FUNCTION pg_catalog.paas_refuse_write() RETURNS trigger LANGUAGE plpgsql SET search_path = pg_catalog, pg_temp AS $f$
BEGIN
  RAISE EXCEPTION 'database % is read-only: it is over its storage quota, or being moved', current_database()
    USING ERRCODE = 'disk_full', HINT = 'Delete rows (then VACUUM FULL), drop tables, or ask for a larger quota.';
END $f$;
CREATE OR REPLACE FUNCTION pg_catalog.paas_refuse_ddl() RETURNS event_trigger LANGUAGE plpgsql SET search_path = pg_catalog, pg_temp AS $f$
BEGIN
  IF (SELECT rolsuper FROM pg_roles WHERE rolname = current_user) OR tg_tag IN ('DROP TABLE', 'DROP INDEX', 'DROP MATERIALIZED VIEW',
      'DROP VIEW', 'DROP SEQUENCE', 'DROP SCHEMA', 'DROP FUNCTION', 'REINDEX') THEN
    RETURN;
  END IF;
  RAISE EXCEPTION 'database % is read-only: it is over its storage quota, or being moved', current_database()
    USING ERRCODE = 'disk_full', HINT = 'Delete rows (then VACUUM FULL), drop tables, or ask for a larger quota.';
END $f$;
DO $do$ BEGIN
  IF NOT EXISTS (SELECT FROM pg_event_trigger WHERE evtname = 'paas_read_only') THEN
    CREATE EVENT TRIGGER paas_read_only ON ddl_command_start EXECUTE FUNCTION pg_catalog.paas_refuse_ddl();
    ALTER EXTENSION plpgsql ADD EVENT TRIGGER paas_read_only;
  END IF;
END $do$;
DO $do$ DECLARE f regprocedure; BEGIN
  FOR f IN SELECT oid FROM pg_proc WHERE pronamespace = 'pg_catalog'::regnamespace AND proname IN (@LO@) LOOP
    EXECUTE format('REVOKE EXECUTE ON FUNCTION %s FROM PUBLIC', f);
  END LOOP;
END $do$;
-- Committed in batches: one lock per table for all of them could fill the server's lock table.
DO $do$ DECLARE r record; n int := 0; name text := 'paas_read_only_' || md5(random()::text); BEGIN
  FOR r IN SELECT t.oid, s.nspname, t.relname FROM pg_class t JOIN pg_namespace s ON s.oid = t.relnamespace
    WHERE @TABLES@ AND t.oid NOT IN (SELECT tgrelid FROM pg_trigger WHERE tgfoid = 'pg_catalog.paas_refuse_write'::regproc) LOOP
    EXECUTE format('CREATE TRIGGER %I BEFORE INSERT OR UPDATE ON %I.%I FOR EACH STATEMENT EXECUTE FUNCTION pg_catalog.paas_refuse_write()', name, r.nspname, r.relname);
    UPDATE pg_trigger SET tgisinternal = true WHERE tgrelid = r.oid AND tgfoid = 'pg_catalog.paas_refuse_write'::regproc;
    n := n + 1;
    IF n % 100 = 0 THEN COMMIT; END IF;
  END LOOP;
END $do$;
\endif
\c postgres
`
	} else {
		sql += `\c @DB@
DO $do$ DECLARE r record; n int := 0; BEGIN
  FOR r IN SELECT g.tgname, s.nspname, t.relname FROM pg_trigger g JOIN pg_class t ON t.oid = g.tgrelid JOIN pg_namespace s ON s.oid = t.relnamespace
    WHERE g.tgfoid = to_regproc('pg_catalog.paas_refuse_write') LOOP
    EXECUTE format('DROP TRIGGER %I ON %I.%I', r.tgname, r.nspname, r.relname);
    n := n + 1;
    IF n % 100 = 0 THEN COMMIT; END IF;
  END LOOP;
END $do$;
-- NULL is the default again: PUBLIC may execute them.
UPDATE pg_proc SET proacl = NULL WHERE pronamespace = 'pg_catalog'::regnamespace AND proname IN (@LO@) AND to_regproc('pg_catalog.paas_refuse_write') IS NOT NULL;
DO $do$ BEGIN
  IF EXISTS (SELECT FROM pg_event_trigger WHERE evtname = 'paas_read_only') THEN
    ALTER EXTENSION plpgsql DROP EVENT TRIGGER paas_read_only;
    DROP EVENT TRIGGER paas_read_only;
  END IF;
END $do$;
DROP FUNCTION IF EXISTS pg_catalog.paas_refuse_ddl();
DROP FUNCTION IF EXISTS pg_catalog.paas_refuse_write();
\c postgres
`
	}
	// Always last: it also reopens what an interrupted run left closed.
	sql += `SELECT 'ALTER DATABASE @DB@ CONNECTION LIMIT -1;' FROM pg_database WHERE datname = @DBLIT@ AND datconnlimit = 0 \gexec
SELECT format('ALTER ROLE %I LOGIN;', r.rolname) FROM pg_roles r WHERE NOT r.rolcanlogin AND @LOGINS@ \gexec
`
	sql = strings.NewReplacer(
		"@TABLES@", "t.relkind IN ('r', 'p') AND t.relpersistence <> 't' AND t.relnamespace NOT IN (SELECT oid FROM pg_namespace WHERE nspname IN ('pg_catalog', 'information_schema') OR nspname LIKE 'pg\\_toast%')",
		// The owner and its extra users (named after it). Not whoever may connect: the owner decides that.
		"@LOGINS@", "NOT r.rolsuper AND (r.rolname = @OWNER@ OR starts_with(r.rolname, @OWNER@ || '_'))",
		"@LO@", pgLargeObjectWriters,
	).Replace(sql)
	sql = strings.NewReplacer("@OWNER@", quoteLit(c.Username), "@DBLIT@", quoteLit(c.DBName), "@DB@", quoteIdent(c.DBName)).Replace(sql)
	return Command{Cmd: []string{"psql", "-q", "-v", "ON_ERROR_STOP=1", "-U", "postgres", "-d", "postgres"}, Env: []string{pgAdminInDB}, Stdin: sql}
}

// mySetReadOnly takes the privileges that add data from every account of the
// database, whoever created it. An extra user keeps DELETE only if it could
// write, which is also how it is recognised when the others are given back.
func mySetReadOnly(f myFamily, c Credentials, on bool) Command {
	db, owner := quoteLit(c.DBName), quoteLit(c.Username)
	account := "QUOTE(User), '@', QUOTE(Host), ';'"
	// Each account loses what it has of these: MySQL refuses to revoke the rest.
	var held []string
	for _, p := range [][2]string{{"Insert_priv", "INSERT"}, {"Update_priv", "UPDATE"}, {"Create_priv", "CREATE"}, {"Alter_priv", "ALTER"}, {"Index_priv", "INDEX"},
		{"Create_tmp_table_priv", "CREATE TEMPORARY TABLES"}, {"Create_view_priv", "CREATE VIEW"}, {"Create_routine_priv", "CREATE ROUTINE"}} {
		held = append(held, "IF("+p[0]+"='Y', '"+p[1]+"', NULL)")
	}
	stmts := "SELECT CONCAT('REVOKE ', p, " + quoteLit(" ON "+quoteMy(c.DBName)+".* FROM ") + ", " + account + ") FROM (SELECT User, Host, CONCAT_WS(', ', " +
		strings.Join(held, ", ") + ") AS p FROM mysql.db WHERE Db=" + db + ") a WHERE p <> ''"
	// An open session keeps the privileges it started with.
	kill := "SELECT CONCAT('KILL ', id, ';') FROM information_schema.processlist WHERE user IN (SELECT User FROM mysql.db WHERE Db=" + db + ")"
	if !on {
		stmts = "SELECT CONCAT(IF(User=" + owner + ", 'GRANT ALL PRIVILEGES', 'GRANT SELECT, INSERT, UPDATE, DELETE'), " +
			quoteLit(" ON "+quoteMy(c.DBName)+".* TO ") + ", " + account + ") FROM mysql.db WHERE Db=" + db + " AND (User=" + owner + " OR Delete_priv='Y')"
		kill = ""
	}
	script := `set -eu
s=$("$C" -uroot -N -r -e "$STMTS")
[ -n "$s" ] || exit 0
printf '%s\nFLUSH PRIVILEGES;\n' "$s" | "$C" -uroot
[ -n "$KILL" ] || exit 0
k=$("$C" -uroot -N -r -e "$KILL")
printf '%s\n' "$k" | "$C" -uroot --force 2>/dev/null || true`
	return Command{Cmd: []string{"sh", "-c", script}, Env: []string{"MYSQL_PWD=" + firstNonEmpty(c.RootPass, c.Password), "C=" + f.client, "STMTS=" + stmts, "KILL=" + kill}}
}
