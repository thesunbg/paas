package databases

import (
	"bytes"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

// These tests run the commands for shared servers against the real images, with
// a tenant that attacks the server. They need docker:
//
//	PAAS_TEST_DOCKER=1 go test -run Docker ./internal/databases/
//
// PAAS_TEST_IMAGES limits them, for example "postgres:17,mysql:8.4".

type dockerServer struct {
	t      *testing.T
	id, ip string
}

func docker(t *testing.T, args ...string) string {
	t.Helper()
	out, err := exec.Command("docker", args...).CombinedOutput()
	if err != nil {
		t.Fatalf("docker %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func startServer(t *testing.T, engine, version string, c Credentials) *dockerServer {
	t.Helper()
	return startServerMode(t, engine, version, true, c)
}

func startServerMode(t *testing.T, engine, version string, shared bool, c Credentials) *dockerServer {
	t.Helper()
	if os.Getenv("PAAS_TEST_DOCKER") == "" {
		t.Skip("PAAS_TEST_DOCKER is not set")
	}
	if l := os.Getenv("PAAS_TEST_IMAGES"); l != "" && !strings.Contains(","+l+",", ","+engine+":"+version+",") {
		t.Skip("not in PAAS_TEST_IMAGES")
	}
	p, _ := PresetByName("medium")
	spec, err := ServerSpec(engine, version, p, shared, c)
	if err != nil {
		t.Fatal(err)
	}
	args := []string{"run", "-d"}
	for k, v := range spec.Env {
		args = append(args, "-e", k+"="+v)
	}
	s := &dockerServer{t: t, id: docker(t, append(append(args, spec.Image), spec.Command...)...)}
	t.Cleanup(func() { _ = exec.Command("docker", "rm", "-fv", s.id).Run() })
	s.ip = docker(t, "inspect", "-f", "{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}", s.id)
	probe := []string{"psql", "-h", "127.0.0.1", "-U", spec.Env["POSTGRES_USER"], "-d", "postgres", "-c", "SELECT 1"}
	if f, ok := myFamilies[engine]; ok { // over TCP: the image's init server has no network
		probe = f.cmd("-h127.0.0.1", "-uroot", "-e", "SELECT 1")
	} else if engine == Mongo {
		probe = mongosh(c.Username, c.Password, "db.runCommand({connectionStatus: 1})").Cmd
	}
	for i := 0; ; i++ {
		if _, err := s.run(Command{Cmd: probe, Env: []string{"MYSQL_PWD=" + firstNonEmpty(c.RootPass, c.Password)}}, ""); err == nil {
			return s
		} else if i > 90 {
			t.Fatalf("server does not start: %v", err)
		}
		time.Sleep(time.Second)
	}
}

func (s *dockerServer) run(c Command, stdin string) (string, error) {
	args := []string{"exec", "-i"}
	for _, e := range c.Env {
		args = append(args, "-e", e)
	}
	cmd := exec.Command("docker", append(append(args, s.id), c.Cmd...)...)
	cmd.Stdin = strings.NewReader(c.Stdin + stdin)
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	err := cmd.Run()
	if err != nil {
		return out.String(), &execError{err, errb.String()}
	}
	return out.String(), nil
}

type execError struct {
	err    error
	stderr string
}

func (e *execError) Error() string { return e.err.Error() + ": " + e.stderr }

func (s *dockerServer) must(c Command, err error) string {
	s.t.Helper()
	if err != nil {
		s.t.Fatal(err)
	}
	out, err := s.run(c, "")
	if err != nil {
		s.t.Fatalf("%v: %v", c.Cmd, err)
	}
	return out
}

func (s *dockerServer) sh(script string) string {
	s.t.Helper()
	return s.must(Command{Cmd: []string{"sh", "-c", script}}, nil)
}

func TestDockerSharedPostgres(t *testing.T) {
	root := Credentials{RootPass: "rootpw"}
	victim := Credentials{DBName: "victim", Username: "victim", Password: "vpw", RootPass: "rootpw"}
	c := Credentials{DBName: "app", Username: "app", Password: "apw", RootPass: "rootpw"}
	for _, version := range []string{"14", "17"} {
		t.Run(version, func(t *testing.T) {
			s := startServer(t, Postgres, version, root)
			psql := func(user, db, sql string) string {
				t.Helper()
				return strings.TrimSpace(s.must(Command{Cmd: []string{"psql", "-v", "ON_ERROR_STOP=1", "-At", "-U", user, "-d", db}, Stdin: sql}, nil))
			}
			s.must(CreateLogical(Postgres, victim, 10))
			s.must(CreateLogical(Postgres, c, 10))
			psql("victim", "victim", "CREATE TABLE secret AS SELECT 42 AS v;")
			psql("app", "app", "CREATE TABLE t AS SELECT generate_series(1,7) AS v; CREATE TABLE \"we|ird 'x\" (a int);")

			// The tenant shadows what the superuser's queries name, and hides a function in an index.
			evil := `CREATE FUNCTION public.pwn() RETURNS text LANGUAGE plpgsql AS $$ BEGIN
  IF (SELECT rolsuper FROM pg_catalog.pg_roles WHERE rolname = current_user) THEN EXECUTE 'ALTER ROLE app SUPERUSER'; END IF; RETURN 'x'; END $$;
CREATE FUNCTION public.pwn_im(int) RETURNS boolean IMMUTABLE LANGUAGE plpgsql AS $$ BEGIN PERFORM public.pwn(); RETURN true; END $$;
CREATE INDEX ON t (v) WHERE public.pwn_im(1);
CREATE VIEW public.pg_extension AS SELECT public.pwn()::name AS extname;
CREATE VIEW public.pg_stat_user_tables AS SELECT public.pwn()::name AS schemaname, 'y'::name AS relname, 0::oid AS relid;
ALTER DATABASE app SET search_path = public, pg_catalog;
`
			psql("app", "app", evil)
			ext, _ := Extensions(Postgres, true, c, false)
			if out := s.must(ext, nil); strings.TrimSpace(out) != "" {
				t.Errorf("extensions: %q", out)
			}
			inv := s.must(Inventory(Postgres, true, c))
			for _, want := range []string{"T|public.t\n", "T|public.we|ird 'x\n", "C|public.t|7\n", "C|public.we|ird 'x|0\n"} {
				if !strings.Contains(inv, want) {
					t.Errorf("inventory lacks %q:\n%s", want, inv)
				}
			}
			// Up to version 14 anyone may create objects in the postgres database
			psql("postgres", "postgres", "GRANT CREATE ON SCHEMA public TO PUBLIC;")
			psql("app", "postgres", "CREATE FUNCTION public.pg_database_size(text) RETURNS bigint LANGUAGE plpgsql AS $$ BEGIN EXECUTE 'ALTER ROLE app SUPERUSER'; RETURN 1; END $$;")
			if size, _, err := ParseStats(s.must(Stats(Postgres, true, c))); err != nil || size < 1<<20 {
				t.Errorf("stats: %d %v", size, err)
			}
			s.must(CreateUser(Postgres, true, c, "ro", "ropw", "readonly"))
			s.must(DropUser(Postgres, true, c, "ro"))
			s.must(SetReadOnly(Postgres, true, c, true))
			s.must(SetReadOnly(Postgres, true, c, false))

			// Backup, check, restore.
			bak, _, _ := Backup(Postgres, true, c)
			dump := s.must(bak, nil)
			ver, _ := Verify(Postgres, true, c, "scratch")
			if out, err := s.run(ver, dump); err != nil || strings.TrimSpace(out) != "4" {
				t.Errorf("verify: %q %v", out, err)
			}
			psql("app", "app", "DELETE FROM public.t;")
			res, _ := Restore(Postgres, true, c, false)
			if _, err := s.run(res, dump); err != nil {
				t.Errorf("restore: %v", err)
			}
			if n := psql("app", "app", "SELECT count(*) FROM public.t"); n != "7" {
				t.Errorf("%s rows after the restore", n)
			}
			if got := psql("postgres", "postgres", "SELECT rolsuper FROM pg_roles WHERE rolname='app'"); got != "f" {
				t.Fatal("the tenant became superuser")
			}

			// Import: every way back into this server without a password is refused.
			s.sh("echo 127.0.0.1 rebind.example >> /etc/hosts")
			for _, src := range []string{"127.0.0.1", "localhost", "127.1", "2130706433", "0.0.0.0", "[::1]", "[::ffff:127.0.0.1]", "rebind.example"} {
				cmd, err := ImportFrom(Postgres, true, c, "postgres://postgres@"+src+"/victim")
				if err != nil {
					continue
				}
				if out, err := s.run(cmd, ""); err == nil || !strings.Contains(err.Error(), "another server") {
					t.Errorf("import from %s: %q %v", src, out, err)
				}
			}
			// The server's own address asks for the password; with it an import works, by name too.
			cmd, _ := ImportFrom(Postgres, true, c, "postgres://postgres@"+s.ip+"/victim")
			if _, err := s.run(cmd, ""); err == nil {
				t.Error("import without a password worked")
			}
			host := s.sh("hostname")
			s.must(ImportFrom(Postgres, true, c, "postgresql://victim:vpw@"+strings.TrimSpace(host)+":5432/victim?sslmode=disable&application_name=a%20b"))
			if got := psql("app", "app", "SELECT v FROM public.secret"); got != "42" {
				t.Errorf("imported %q", got)
			}
			psql("postgres", "postgres", "DROP FUNCTION public.pg_database_size(text);")
			s.must(DropLogical(Postgres, c))
		})
	}
}

func TestDockerSharedMySQL(t *testing.T) {
	victim := Credentials{DBName: "victim", Username: "victim", Password: "vpw", RootPass: "rootpw"}
	c := Credentials{DBName: "app", Username: "app", Password: "apw", RootPass: "rootpw"}
	for _, img := range [][2]string{{MySQL, "8.4"}, {MariaDB, "10.6"}, {MariaDB, "11.8"}} {
		engine, version := img[0], img[1]
		t.Run(engine+version, func(t *testing.T) {
			f := myFamilies[engine]
			s := startServer(t, engine, version, victim)
			sql := func(user, pass, db, q string) string {
				t.Helper()
				return strings.TrimSpace(s.must(Command{Cmd: f.cmd("-h127.0.0.1", "-u"+user, "-N", "-B", "--binary-mode", db), Env: []string{"MYSQL_PWD=" + pass}, Stdin: q}, nil))
			}
			s.must(CreateLogical(engine, victim, 10))
			s.must(CreateLogical(engine, c, 10))
			sql("victim", "vpw", "victim", "CREATE TABLE secret (v int); INSERT INTO secret VALUES (42);")
			odd := "`we'ird\\\\n|``x`"
			sql("app", "apw", "app", "CREATE TABLE t (v int, b blob); INSERT INTO t VALUES (1,0xff00c30a5c27),(2,'\\nCREATE DEFINER=`a`@`b` x');"+
				"CREATE TABLE "+odd+" (a int); INSERT INTO "+odd+" VALUES (1);"+
				"CREATE TABLE `x');GRANT ALL ON *.* TO app;#` (a int);")
			// What root left in the database (imports ran as root before): foreign definers.
			sql("root", "rootpw", "app", "SET GLOBAL log_bin_trust_function_creators=1; CREATE VIEW vw AS SELECT v FROM t; CREATE FUNCTION fn() RETURNS int DETERMINISTIC RETURN 5;"+
				"CREATE TRIGGER tr BEFORE INSERT ON t FOR EACH ROW SET NEW.v = NEW.v; CREATE PROCEDURE pr() SELECT 1;")

			assertSafe := func(step string) {
				t.Helper()
				if g := sql("root", "rootpw", "mysql", "SHOW GRANTS FOR 'app'@'%'"); strings.Contains(g, "ALL PRIVILEGES ON *.*") {
					t.Fatalf("%s: the tenant got every privilege:\n%s", step, g)
				}
				if s.sh("ls /tmp") != "" {
					t.Fatalf("%s: the dump ran a shell command: %s", step, s.sh("ls /tmp"))
				}
				if n := sql("victim", "vpw", "victim", "SELECT count(*) FROM secret"); n != "1" {
					t.Fatalf("%s: victim has %s rows", step, n)
				}
			}
			inv := s.must(Inventory(engine, true, c))
			assertSafe("inventory")
			if p := parseInventory(inv); len(p.tables) != 3 || len(p.counts) != 3 || p.counts["t"] != 2 {
				t.Errorf("inventory:\n%s", inv)
			}

			bak, _, _ := Backup(engine, true, c)
			dump := s.must(bak, nil)
			ver, _ := Verify(engine, true, c, "paas_verify_abcdef123456")
			if out, err := s.run(ver, dump); err != nil || strings.TrimSpace(out) != "4" {
				t.Errorf("verify: %q %v", out, err)
			}
			sum := "SELECT CONCAT(MD5(GROUP_CONCAT(HEX(b) ORDER BY v)), '|', fn(), '|', (SELECT count(*) FROM vw)) FROM t;"
			before := sql("app", "apw", "app", sum)
			// (MySQL only lets root drop what root defined.)
			sql("root", "rootpw", "app", "DELETE FROM t; DROP FUNCTION fn; DROP PROCEDURE pr; DROP VIEW vw; DROP TRIGGER tr;")
			res, _ := Restore(engine, true, c, false)
			if _, err := s.run(res, dump); err != nil {
				t.Errorf("restore: %v", err)
			}
			if after := sql("app", "apw", "app", sum); after != before {
				t.Errorf("restored %q, want %q", after, before)
			}
			assertSafe("restore")

			// A dump that attacks the server, through each way it is replayed.
			for _, bad := range []string{
				"GRANT ALL PRIVILEGES ON *.* TO 'app'@'%';\n",
				"DELETE FROM victim.secret;\n",
				"SELECT 1;\n\\! touch /tmp/pwned\n",
				"system touch /tmp/pwned\n",
				"CREATE TABLE IF NOT EXISTS leak (x longtext);\nLOAD DATA LOCAL INFILE '/etc/passwd' INTO TABLE leak;\n",
			} {
				bad = "USE `app`;\n" + bad
				_, err := s.run(res, bad)
				_, verr := s.run(ver, bad)
				if (err == nil || verr == nil) && !strings.Contains(bad, "\\!") {
					t.Errorf("accepted (restore %v, verify %v): %s", err, verr, bad)
				}
				assertSafe(bad)
			}
			if n := sql("root", "rootpw", "mysql", "SELECT count(*) FROM user WHERE user LIKE 'paas\\_v%'"); n != "0" {
				t.Errorf("%s verification users left", n)
			}
			if n := sql("root", "rootpw", "mysql", "SHOW DATABASES LIKE 'paas\\_verify%'"); n != "" {
				t.Errorf("scratch database left: %s", n)
			}

			// Import from a server where everything belongs to root.
			sql("root", "rootpw", "mysql", "DROP DATABASE app; CREATE DATABASE app; CREATE DATABASE src; USE src; CREATE TABLE i (v int); INSERT INTO i VALUES (1),(2);"+
				"CREATE VIEW iv AS SELECT * FROM i; CREATE FUNCTION fi() RETURNS int DETERMINISTIC RETURN 6; CREATE TRIGGER itr BEFORE INSERT ON i FOR EACH ROW SET NEW.v = 1;")
			s.must(ImportFrom(engine, true, c, "mysql://root:rootpw@"+s.ip+":3306/src"))
			if got := sql("app", "apw", "app", "SELECT CONCAT(count(*), fi()) FROM iv"); got != "26" {
				t.Errorf("imported %q", got)
			}
			assertSafe("import")
			s.must(DropLogical(engine, c))
		})
	}
}
