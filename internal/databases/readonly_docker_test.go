package databases

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

// Read-only mode against real servers (see shared_docker_test.go): the tenant
// cannot add data by any login, can free space, and gets everything back.

func TestDockerReadOnlyPostgres(t *testing.T) {
	c := Credentials{DBName: "app", Username: "app", Password: "apw", RootPass: "rootpw"}
	other := Credentials{DBName: "other", Username: "other", Password: "opw", RootPass: "rootpw"}
	for _, version := range []string{"14", "17", "18"} {
		t.Run(version, func(t *testing.T) {
			s := startServer(t, Postgres, version, Credentials{RootPass: "rootpw"})
			try := func(user, db, sql string) (string, error) {
				out, err := s.run(Command{Cmd: []string{"psql", "-v", "ON_ERROR_STOP=1", "-qAt", "-U", user, "-d", db}, Stdin: sql}, "")
				return strings.TrimSpace(out), err
			}
			psql := func(user, db, sql string) string {
				t.Helper()
				out, err := try(user, db, sql)
				if err != nil {
					t.Fatalf("%s: %s: %v", user, sql, err)
				}
				return out
			}
			s.must(CreateLogical(Postgres, c, 20))
			s.must(CreateLogical(Postgres, other, 20))
			s.must(CreateUser(Postgres, true, c, "app_rw", "pw", "readwrite"))
			s.must(CreateUser(Postgres, true, c, "app_ro", "pw", "readonly"))
			psql("app", "app", `CREATE TABLE t (id int PRIMARY KEY, v text);
INSERT INTO t SELECT g, repeat('x', 100) FROM generate_series(1, 20000) g;
CREATE TABLE child (id int REFERENCES t(id));
CREATE TABLE cascades (id int REFERENCES t(id) ON DELETE CASCADE);
INSERT INTO cascades VALUES (2);
CREATE TABLE "od'd %I" (a int);
CREATE TABLE part (a int) PARTITION BY RANGE (a);
CREATE TABLE part1 PARTITION OF part FOR VALUES FROM (0) TO (10);
CREATE TABLE log (v text);
CREATE TABLE ruled (a int);
INSERT INTO ruled VALUES (1);
CREATE RULE r AS ON DELETE TO ruled DO ALSO INSERT INTO log VALUES ('x');
CREATE VIEW vw AS SELECT * FROM t;
CREATE MATERIALIZED VIEW mv AS SELECT * FROM t;
CREATE SEQUENCE sq;
SELECT lo_create(4242);
CREATE FUNCTION def(q text) RETURNS void SECURITY DEFINER LANGUAGE plpgsql AS $$ BEGIN EXECUTE q; END $$;
GRANT EXECUTE ON FUNCTION def(text) TO app_ro;
CREATE FUNCTION idx(int) RETURNS int IMMUTABLE LANGUAGE plpgsql AS $$ BEGIN PERFORM public.def('INSERT INTO public.log VALUES (1)'); RETURN 1; EXCEPTION WHEN disk_full THEN RETURN 1; END $$;
CREATE INDEX ON t (idx(id)) WHERE id < 5;
CREATE FUNCTION trg() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RETURN NEW; END $$;
CREATE TRIGGER paas_read_only BEFORE INSERT ON t FOR EACH ROW EXECUTE FUNCTION trg();
TRUNCATE log;`)
			triggers := func() string {
				return strings.TrimSpace(s.must(Command{Cmd: []string{"psql", "-qAt", "-U", "postgres", "-d", "app"}, Env: []string{pgAdminInDB}, Stdin: `SELECT (SELECT count(*) FROM pg_trigger WHERE tgname LIKE 'paas\_read\_only\_%') || ' ' || (SELECT count(*) FROM pg_event_trigger) || ' ' || (SELECT count(*) FROM pg_proc WHERE proname LIKE 'paas\_%' OR proname LIKE 'lo%' AND proacl IS NOT NULL AND pronamespace = 'pg_catalog'::regnamespace)`}, nil))
			}
			clean := triggers()
			// Defaults of the database that would stop the administrator's session.
			psql("app", "app", `ALTER DATABASE app SET default_transaction_read_only = on; ALTER DATABASE app SET statement_timeout = 1;
ALTER DATABASE app SET idle_in_transaction_session_timeout = 1;`)
			_, _ = try("app", "postgres", "ALTER DATABASE app SET role = 'app'")
			_, _ = try("app", "postgres", "ALTER DATABASE app SET transaction_timeout = 1") // 17+

			// A session that holds every lock and reconnects when it is closed.
			stop := make(chan struct{})
			done := make(chan struct{})
			go func() {
				defer close(done)
				for {
					select {
					case <-stop:
						return
					default:
						_, _ = try("app", "app", "SET statement_timeout=0; SET default_transaction_read_only=off; SET idle_in_transaction_session_timeout=0; BEGIN; LOCK TABLE t IN ACCESS EXCLUSIVE MODE; SELECT pg_sleep(60);")
					}
				}
			}()
			time.Sleep(2 * time.Second)
			s.must(SetReadOnly(Postgres, true, c, true))
			close(stop)
			s.must(SetReadOnly(Postgres, true, c, true)) // again: nothing to do
			psql("postgres", "postgres", "SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE usename='app'")
			<-done
			psql("app", "postgres", "ALTER DATABASE app RESET statement_timeout; ALTER DATABASE app RESET idle_in_transaction_session_timeout; ALTER DATABASE app RESET role;")

			size := func() int64 {
				n, _, err := ParseStats(s.must(Stats(Postgres, true, c)))
				if err != nil {
					t.Fatal(err)
				}
				return n
			}
			before := size()
			for _, user := range []string{"app", "app_rw", "app_ro"} {
				for _, q := range []string{
					"INSERT INTO t VALUES (0, 'x')", "UPDATE t SET v = 'y'", "COPY t FROM STDIN;\n0\tx\n\\.\n", "INSERT INTO vw VALUES (0, 'x')",
					"INSERT INTO t VALUES (1, 'x') ON CONFLICT (id) DO UPDATE SET v = 'z'", "INSERT INTO part VALUES (1)", "INSERT INTO part1 VALUES (1)",
					"DELETE FROM ruled", "SELECT def('INSERT INTO log VALUES (1)')", "SELECT def('CREATE TABLE d (a int)')",
					"SET default_transaction_read_only = off; INSERT INTO log VALUES ('x')",
					"CREATE TABLE n (a int)", "CREATE TEMP TABLE n (a int)", "SELECT * INTO n FROM t", "CREATE TABLE n AS SELECT * FROM t", "CREATE SCHEMA s",
					"CREATE INDEX ON t (v)", "REFRESH MATERIALIZED VIEW mv", "ALTER TABLE t ADD COLUMN w text DEFAULT 'x'", "ALTER TABLE t DISABLE TRIGGER ALL",
					"DO $$ DECLARE n text; BEGIN SELECT tgname INTO n FROM pg_trigger WHERE tgname LIKE 'paas\\_read\\_only\\_%' LIMIT 1; EXECUTE format('DROP TRIGGER %I ON t', n); END $$",
					"DROP EVENT TRIGGER paas_read_only", "ALTER EVENT TRIGGER paas_read_only DISABLE", "DROP EXTENSION plpgsql CASCADE", "DROP FUNCTION pg_catalog.paas_refuse_write() CASCADE",
					"SET session_replication_role = replica", "GRANT ALL ON t TO app_rw", "CREATE FUNCTION f() RETURNS int LANGUAGE sql AS 'SELECT 1'",
					"SELECT lo_create(1)", "SELECT lo_creat(-1)", "SELECT lo_from_bytea(0, 'x')", "SELECT lo_put(4242, 0, 'x')", "BEGIN; SELECT lowrite(lo_open(4242, 131072), 'x'); COMMIT", "CREATE EXTENSION hstore",
				} {
					if out, err := try(user, "app", q); err == nil {
						t.Errorf("%s: %s worked: %s", user, q, out)
					}
				}
			}
			_, _ = try("app", "app", "ANALYZE t") // runs the function of the index as the owner
			if n := psql("app", "app", "SELECT count(*) FROM log"); n != "0" {
				t.Errorf("%s rows written", n)
			}
			if after := size(); after > before+1<<20 {
				t.Errorf("grew from %d to %d", before, after)
			}
			// A new extra user is bound too.
			s.must(CreateUser(Postgres, true, c, "app_new", "pw", "readwrite"))
			if _, err := try("app_new", "app", "INSERT INTO log VALUES ('x')"); err == nil {
				t.Error("a new user can write")
			}
			// Other databases of the server are not touched.
			psql("other", "other", "CREATE TABLE o (a int); INSERT INTO o VALUES (1); UPDATE o SET a = 2;")

			// Backups taken now restore later, and hold nothing of this.
			bak, _, _ := Backup(Postgres, true, c)
			dump := s.must(bak, nil)
			list, err := s.run(Command{Cmd: []string{"pg_restore", "-f", "-"}}, dump)
			if err != nil || strings.Contains(list, "paas_refuse") || strings.Contains(list, "EVENT TRIGGER") || strings.Contains(list, "paas_read_only_") {
				t.Errorf("the dump holds the read-only mode (%v)", err)
			}
			ver, _ := Verify(Postgres, true, c, "scratch")
			if out, err := s.run(ver, dump); err != nil {
				t.Errorf("verify: %q %v", out, err)
			}

			// Space can be freed, also where foreign keys point.
			psql("app", "app", "SELECT count(*) FROM t; DELETE FROM t WHERE id > 1;")
			psql("app_rw", "app", "DELETE FROM t WHERE id = 1; SELECT nextval('sq');")
			psql("app", "app", "VACUUM FULL t")
			psql("app", "app", "DROP MATERIALIZED VIEW mv; TRUNCATE cascades; SELECT lo_unlink(4242); DROP TABLE part;")
			if after := size(); after >= before-1<<20 {
				t.Errorf("deleting freed nothing: %d, was %d", after, before)
			}

			s.must(SetReadOnly(Postgres, true, c, false))
			s.must(SetReadOnly(Postgres, true, c, false))
			if got := triggers(); got != clean {
				t.Errorf("left behind: %q, was %q", got, clean)
			}
			psql("app", "app", "INSERT INTO t VALUES (1, 'x'); UPDATE t SET v = 'y'; INSERT INTO child VALUES (1); CREATE TABLE n (a int); SELECT lo_create(1); DELETE FROM ruled; ALTER TABLE t ADD w int; CREATE EXTENSION hstore;")
			psql("app_rw", "app", "INSERT INTO t VALUES (2, 'x'); UPDATE t SET v = 'z';")
			if _, err := try("app_ro", "app", "INSERT INTO t VALUES (3, 'x')"); err == nil {
				t.Error("the readonly user can write")
			}
			res, _ := Restore(Postgres, true, c, false)
			if _, err := s.run(res, dump); err != nil {
				t.Errorf("restore: %v", err)
			}
			psql("app", "app", "INSERT INTO t VALUES (-1, 'x')")
			dump = s.must(bak, nil)
			if _, err := s.run(res, dump); err != nil {
				t.Errorf("restore of a dump taken after: %v", err)
			}
		})
	}
}

func TestDockerReadOnlyManyTables(t *testing.T) {
	c := Credentials{DBName: "app", Username: "app", Password: "apw", RootPass: "rootpw"}
	s := startServer(t, Postgres, "17", Credentials{RootPass: "rootpw"})
	s.must(CreateLogical(Postgres, c, 20))
	s.must(Command{Cmd: []string{"psql", "-v", "ON_ERROR_STOP=1", "-U", "app", "-d", "app"},
		Stdin: "DO $$ BEGIN FOR i IN 1..30000 LOOP EXECUTE 'CREATE TABLE t' || i || ' (a int)'; IF i % 500 = 0 THEN COMMIT; END IF; END LOOP; END $$;"}, nil)
	for _, on := range []bool{true, true, false} {
		start := time.Now()
		s.must(SetReadOnly(Postgres, true, c, on))
		t.Logf("read-only %v: %s", on, time.Since(start))
	}
}

func TestDockerReadOnlyMySQL(t *testing.T) {
	c := Credentials{DBName: "app_x", Username: "app_x", Password: "apw", RootPass: "rootpw"}
	for _, img := range [][2]string{{MySQL, "8.4"}, {MariaDB, "10.6"}, {MariaDB, "11.8"}} {
		engine := img[0]
		t.Run(engine+img[1], func(t *testing.T) {
			f := myFamilies[engine]
			s := startServer(t, engine, img[1], c)
			try := func(user, q string) (string, error) {
				pass := map[string]string{"app_x": "apw", "root": "rootpw"}[user]
				if pass == "" {
					pass = "pw"
				}
				out, err := s.run(Command{Cmd: f.cmd("-h127.0.0.1", "-u"+user, "-N", "-B", "app_x"), Env: []string{"MYSQL_PWD=" + pass}, Stdin: q}, "")
				return strings.TrimSpace(out), err
			}
			sql := func(user, q string) string {
				t.Helper()
				out, err := try(user, q)
				if err != nil {
					t.Fatalf("%s: %s: %v", user, q, err)
				}
				return out
			}
			grants := func(user string) string { return sql("root", fmt.Sprintf("SHOW GRANTS FOR '%s'@'%%'", user)) }
			s.must(CreateLogical(engine, c, 20))
			s.must(CreateUser(engine, true, c, "app_x_rw", "pw", "readwrite"))
			s.must(CreateUser(engine, true, c, "app_x_ro", "pw", "readonly"))
			sql("root", "SET GLOBAL log_bin_trust_function_creators=1")
			sql("app_x", "CREATE TABLE t (id int PRIMARY KEY, v text); INSERT INTO t VALUES (1,'a'),(2,'b'),(3,'c'); CREATE TABLE l (v text);"+
				"CREATE TABLE child (id int, FOREIGN KEY (id) REFERENCES t(id) ON DELETE CASCADE); INSERT INTO child VALUES (3);"+
				"CREATE TRIGGER tr AFTER DELETE ON child FOR EACH ROW SET @x = 1;"+
				"CREATE VIEW vw AS SELECT * FROM t; CREATE PROCEDURE p() SQL SECURITY DEFINER INSERT INTO l VALUES ('x');")
			before := map[string]string{}
			for _, u := range []string{"app_x", "app_x_rw", "app_x_ro"} {
				before[u] = grants(u)
			}

			// An open session does not keep writing.
			done := make(chan error, 1)
			go func() { _, err := try("app_x_rw", "SELECT SLEEP(15); INSERT INTO l VALUES ('late');"); done <- err }()
			time.Sleep(2 * time.Second)
			s.must(SetReadOnly(engine, true, c, true))
			s.must(SetReadOnly(engine, true, c, true))
			if err := <-done; err == nil {
				t.Error("an open session kept its privileges")
			}
			ro := c
			ro.ReadOnly = true
			s.must(CreateUser(engine, true, ro, "app_x_new", "pw", "readwrite"))
			for _, user := range []string{"app_x", "app_x_rw", "app_x_ro", "app_x_new"} {
				for _, q := range []string{
					"INSERT INTO t VALUES (9,'x')", "UPDATE t SET v='y'", "REPLACE INTO t VALUES (1,'x')", "INSERT INTO vw VALUES (9,'x')", "CALL p()",
					"CREATE TABLE n (a int)", "CREATE TABLE n AS SELECT * FROM t", "CREATE TEMPORARY TABLE n (a int)", "ALTER TABLE t ADD w int", "CREATE INDEX i ON t (v(5))",
					"CREATE VIEW v2 AS SELECT 1", "CREATE PROCEDURE q() SELECT 1", "GRANT INSERT ON app_x.* TO app_x_rw", "SET GLOBAL read_only=0",
				} {
					if out, err := try(user, q); err == nil {
						t.Errorf("%s: %s worked: %s", user, q, out)
					}
				}
			}
			if n := sql("root", "SELECT count(*) FROM l"); n != "0" {
				t.Errorf("%s rows written", n)
			}
			sql("app_x", "SELECT count(*) FROM t; DELETE FROM t WHERE id=3; TRUNCATE l;")
			sql("app_x_rw", "DELETE FROM t WHERE id=2")
			if _, err := try("app_x_ro", "DELETE FROM t"); err == nil {
				t.Error("the readonly user can delete")
			}

			s.must(SetReadOnly(engine, true, c, false))
			for u, want := range before {
				if got := grants(u); got != want {
					t.Errorf("%s has\n%s\nwant\n%s", u, got, want)
				}
			}
			sql("app_x", "INSERT INTO t VALUES (9,'x'); UPDATE t SET v='y'; CALL p(); CREATE TABLE n (a int); ALTER TABLE n ADD b int; DROP TABLE n;")
			sql("app_x_rw", "INSERT INTO t VALUES (10,'x'); UPDATE t SET v='y';")
			sql("app_x_new", "INSERT INTO t VALUES (11,'x');")
			if _, err := try("app_x_ro", "INSERT INTO t VALUES (12,'x')"); err == nil {
				t.Error("the readonly user can write")
			}
		})
	}
}
