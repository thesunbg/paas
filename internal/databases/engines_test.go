package databases

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestParseStats(t *testing.T) {
	for in, want := range map[string][2]int64{
		"8123456 3\n":            {8123456, 3},
		"8123456\t3\n":           {8123456, 3},
		"Warning: x\n1048576 12": {1048576, 12},
	} {
		size, conns, err := ParseStats(in)
		if err != nil || size != want[0] || int64(conns) != want[1] {
			t.Errorf("%q: got %d %d %v", in, size, conns, err)
		}
	}
	if _, _, err := ParseStats(""); err == nil {
		t.Error("empty output must fail")
	}
}

func TestVersions(t *testing.T) {
	if img, _ := ImageFor(Postgres, "16"); img != "docker.io/library/postgres:16" {
		t.Fatalf("16 %s", img)
	}
	if img, _ := ImageFor(MariaDB, "11.8"); img != "docker.io/library/mariadb:11.8" {
		t.Fatalf("mariadb %s", img)
	}
	if img, _ := ImageFor(MySQL, "8.4"); img != "docker.io/library/mysql:8.4" {
		t.Fatalf("mysql %s", img)
	}
	if _, err := ImageFor(MySQL, "11.8"); err == nil {
		t.Fatal("mysql accepted a MariaDB version")
	}
	for _, v := range []string{"", "9.6", "17@sha256:abc", "../x", "17-alpine", "1"} {
		if _, err := ImageFor(Postgres, v); err == nil {
			t.Fatalf("version %q accepted", v)
		}
	}
	if v := ParseVersion("mongod version v7.0.14\\nBuild Info"); v != "7.0.14" {
		t.Fatalf("parse %q", v)
	}
	if v := ParseVersion("Redis server v=7.4.1 sha=00000000"); v != "7.4.1" {
		t.Fatalf("parse %q", v)
	}
}

func TestStatus(t *testing.T) {
	day := func(y int, m time.Month, d int) time.Time { return time.Date(y, m, d, 0, 0, 0, 0, time.UTC) }
	v := Version{"x", day(2026, 11, 12)}
	for _, c := range []struct {
		now  time.Time
		want string
	}{
		{day(2026, 11, 12).Add(-time.Nanosecond), StatusEnding},
		{day(2026, 11, 12), StatusEOL},
		{day(2026, 11, 13), StatusEOL},
		{v.EOL.Add(-EndingWindow), StatusOK},                       // exactly 180 days left
		{v.EOL.Add(-EndingWindow + time.Nanosecond), StatusEnding}, // just under
		{day(2020, 1, 1), StatusOK},
	} {
		if got := Status(v, c.now); got != c.want {
			t.Errorf("now=%v: got %s, want %s", c.now, got, c.want)
		}
	}
	if got := Status(Version{Name: "8"}, day(2100, 1, 1)); got != StatusOK {
		t.Errorf("no EOL date: got %s", got)
	}
}

func TestCheckCreate(t *testing.T) {
	now := time.Date(2026, 10, 20, 0, 0, 0, 0, time.UTC)
	for _, c := range []struct {
		engine, version, status string
		err                     string // "" ok, "eol", "bad"
	}{
		{MariaDB, "10.6", "", "eol"},
		{MySQL, "8.4", StatusOK, ""},
		{MySQL, "10.6", "", "bad"},
		{Mongo, "6.0", "", "eol"},
		{Postgres, "14", StatusEnding, ""},
		{Postgres, "17", StatusOK, ""},
		{Redis, "8", StatusOK, ""},
		{Postgres, "17@sha256:0123", "", "bad"},
		{Postgres, "../x", "", "bad"},
		{"nope", "1", "", "bad"},
	} {
		st, err := CheckCreate(c.engine, c.version, now)
		var eol *ErrEOL
		switch {
		case c.err == "eol" && !errors.As(err, &eol):
			t.Errorf("%s %s: want ErrEOL, got %v", c.engine, c.version, err)
		case c.err == "bad" && (err == nil || errors.As(err, &eol)):
			t.Errorf("%s %s: want lookup error, got %v", c.engine, c.version, err)
		case c.err == "" && (err != nil || st != c.status):
			t.Errorf("%s %s: got %s, %v; want %s", c.engine, c.version, st, err, c.status)
		}
	}
}

// A new database without an explicit version gets the default, and a template, compose
// import or prisma flow that omits one must not hit an EOL gate.
func TestDefaultVersionsNotEOL(t *testing.T) {
	for name, e := range Engines {
		if _, err := CheckCreate(name, e.DefaultVersion, time.Now()); err != nil {
			t.Errorf("%s default %s: %v", name, e.DefaultVersion, err)
		}
	}
}

// The MySQL family shares SQL and differs in binaries, image env variables and server flags.
func TestMySQLFamily(t *testing.T) {
	c := Credentials{DBName: "app", Username: "u", Password: "p", RootPass: "r"}
	preset, _ := PresetByName("small")
	for _, tc := range []struct {
		engine, version              string
		client, dump, server, prefix string
		perfSchemaOff                bool
	}{
		{MariaDB, "11.8", "mariadb", "mariadb-dump", "mariadbd", "MARIADB", true},
		{MySQL, "8.4", "mysql", "mysqldump", "mysqld", "MYSQL", false},
	} {
		t.Run(tc.engine, func(t *testing.T) {
			// Shared server: only the root password. Dedicated: also the app database and user.
			sh, err := ServerSpec(tc.engine, tc.version, preset, true, c)
			if err != nil {
				t.Fatal(err)
			}
			if sh.Env[tc.prefix+"_ROOT_PASSWORD"] != "r" || len(sh.Env) != 1 {
				t.Errorf("shared env %v", sh.Env)
			}
			if sh.Command[1] != tc.server {
				t.Errorf("server %q, want %q", sh.Command[1], tc.server)
			}
			if has := slices.Contains(sh.Command, "--performance-schema=OFF"); has != tc.perfSchemaOff {
				t.Errorf("performance-schema flag present=%v", has)
			}
			if sh.Language != tc.engine {
				t.Errorf("language %q", sh.Language)
			}
			ded, _ := ServerSpec(tc.engine, tc.version, preset, false, c)
			if ded.Env[tc.prefix+"_ROOT_PASSWORD"] != "r" || ded.Env[tc.prefix+"_DATABASE"] != "app" ||
				ded.Env[tc.prefix+"_USER"] != "u" || ded.Env[tc.prefix+"_PASSWORD"] != "p" {
				t.Errorf("dedicated env %v", ded.Env)
			}
			for k := range ded.Env {
				if !strings.HasPrefix(k, tc.prefix+"_") {
					t.Errorf("env %s has the other family's prefix", k)
				}
			}
			// Every client command runs the family's own client and logs in as root.
			create, _ := CreateLogical(tc.engine, c, 10)
			drop, _ := DropLogical(tc.engine, c)
			ro, _ := SetReadOnly(tc.engine, true, c, true)
			rw, _ := SetReadOnly(tc.engine, true, c, false)
			user, _ := CreateUser(tc.engine, true, c, "x", "y", "readonly")
			dropU, _ := DropUser(tc.engine, true, c, "x")
			pw, _ := SetPassword(tc.engine, true, c, "x", "z")
			stats, _ := Stats(tc.engine, true, c)
			restore, _ := Restore(tc.engine, false, c, false) // dedicated: the server is the tenant's
			ver := VersionCommand(tc.engine, true, c)
			for name, cmd := range map[string]Command{"create": create, "drop": drop, "user": user, "dropuser": dropU, "pw": pw, "stats": stats, "restore": restore, "version": ver} {
				if len(cmd.Cmd) < 2 || cmd.Cmd[0] != tc.client || cmd.Cmd[1] != "-uroot" || cmd.Env[0] != "MYSQL_PWD=r" {
					t.Errorf("%s: %v %v", name, cmd.Cmd, cmd.Env)
				}
			}
			if !strings.Contains(ver.Cmd[len(ver.Cmd)-1], "SELECT VERSION()") {
				t.Errorf("version query %v", ver.Cmd)
			}
			main, _ := SetMainPassword(tc.engine, true, c, "new")
			bak, ext, _ := Backup(tc.engine, true, c)
			for name, cmd := range map[string]Command{"ro": ro, "rw": rw, "main password": main} {
				if cmd.Env[0] != "MYSQL_PWD=r" || cmd.Env[1] != "C="+tc.client && cmd.Env[2] != "C="+tc.client {
					t.Errorf("%s: %v %v", name, cmd.Cmd, cmd.Env)
				}
			}
			if !strings.Contains(strings.Join(ro.Env, " "), "SELECT CONCAT('REVOKE '") || !strings.Contains(strings.Join(rw.Env, " "), "GRANT ALL PRIVILEGES") {
				t.Errorf("read-only SQL: %q / %q", ro.Env, rw.Env)
			}
			if !strings.Contains(create.Stdin, "CREATE USER IF NOT EXISTS 'u'@'%' IDENTIFIED BY 'p' WITH MAX_USER_CONNECTIONS 10") {
				t.Errorf("create SQL: %q", create.Stdin)
			}
			if bak.Cmd[0] != tc.dump && !slices.Contains(bak.Env, "D="+tc.dump) || ext != "sql" {
				t.Errorf("backup %v %s", bak.Cmd, ext)
			}
			if got := URL(tc.engine, Credentials{Host: "h", Port: 3306, Username: "u", Password: "p", DBName: "app"}); got != "mysql://u:p@h:3306/app" {
				t.Errorf("url %s", got)
			}
			// Import: the family's dump tool, and the MariaDB-only certificate flag only for it.
			imp, err := ImportFrom(tc.engine, true, c, "mysql://a:b@old:3306/src")
			if err != nil {
				t.Fatal(err)
			}
			script := imp.Cmd[2]
			if !strings.Contains(script, "D="+tc.dump+";") || !strings.Contains(script, tc.client+" --binary-mode --local-infile=0 -h127.0.0.1 -u\"$DST_USER\" 'app'") {
				t.Errorf("import script uses the wrong tools:\n%s", script)
			}
			// Shared server: the dump is never replayed as root.
			res, _ := Restore(tc.engine, true, c, false)
			for name, s := range map[string]string{"import": script, "restore": res.Cmd[2]} {
				if strings.Count(s, "-uroot") != 1 || !strings.Contains(s, "-uroot -e \"SET GLOBAL log_bin_trust") {
					t.Errorf("%s uses root for more than the server setting:\n%s", name, s)
				}
			}
			if _, err := ImportFrom(tc.engine, true, c, "mysql://a:b@old:3306/--all-databases"); err == nil {
				t.Error("a database name that is an option was accepted")
			}
			other := "mysqldump"
			if tc.engine == MySQL {
				other = "mariadb-dump"
			}
			if strings.Contains(script, other) {
				t.Errorf("import script mentions %s:\n%s", other, script)
			}
			if has := strings.Contains(script, "skip-ssl-verify-server-cert"); has && tc.engine == MySQL {
				t.Errorf("MySQL import carries the MariaDB certificate flag")
			}
		})
	}
}

// TestPostgresRestoreNeverSuperuser guards the privilege-escalation fix: on a
// shared server a tenant-controlled dump must be replayed as the tenant's own
// NOSUPERUSER login role, never as "postgres" with --role=. A superuser restore
// lets a crafted archive RESET ROLE back to the superuser and reach RCE and
// every other tenant's data on the shared instance.
func TestPostgresRestoreNeverSuperuser(t *testing.T) {
	c := Credentials{Username: "tenant_x", Password: "pw", DBName: "tenant_x", RootPass: "rootpw"}
	flat := func(cmd Command) string { return strings.Join(cmd.Cmd, " ") }

	restore, err := Restore(Postgres, true, c, false)
	if err != nil {
		t.Fatal(err)
	}
	imp, err := ImportFrom(Postgres, true, c, "postgres://a:b@old:5432/src")
	if err != nil {
		t.Fatal(err)
	}
	ver, err := Verify(Postgres, true, c, "scratch_db")
	if err != nil {
		t.Fatal(err)
	}

	for name, s := range map[string]string{"restore": flat(restore), "import": flat(imp), "verify": flat(ver)} {
		if strings.Contains(s, "-U postgres") || strings.Contains(s, "--role=") {
			t.Errorf("%s replays the dump as the superuser (escalation risk): %s", name, s)
		}
		if !strings.Contains(s, "-U tenant_x") && !strings.Contains(s, "-U 'tenant_x'") && !strings.Contains(s, `-U "$U"`) {
			t.Errorf("%s does not restore as the tenant login role: %s", name, s)
		}
	}

	// The restore command must carry the tenant password so the non-superuser
	// login can authenticate.
	if !slices.Contains(restore.Env, "PGPASSWORD=pw") {
		t.Errorf("restore is missing the tenant password: %v", restore.Env)
	}

	// Verify's admin DDL may still use the superuser to create the scratch
	// database, but that database is owned by the tenant, and the untrusted
	// pg_restore step is the one that drops to the tenant role.
	if !strings.Contains(flat(ver), `CREATE DATABASE \"$V\" OWNER \"$U\"`) {
		t.Errorf("verify scratch database is not owned by the tenant: %s", flat(ver))
	}

	// Roles on shared servers are created without superuser powers.
	create, err := CreateLogical(Postgres, c, 10)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(create.Stdin, "NOSUPERUSER") || !strings.Contains(create.Stdin, "NOCREATEROLE") {
		t.Errorf("shared role is not created NOSUPERUSER: %s", create.Stdin)
	}
}

func TestImportSource(t *testing.T) {
	c := Credentials{Username: "u", Password: "p", DBName: "d"}
	for _, bad := range []string{
		"postgres://postgres@127.0.0.1/x", "postgres://postgres@localhost/x", "postgres://postgres@LOCALHOST./x", "postgres://postgres@[::1]/x",
		"postgres://postgres@[::ffff:127.0.0.1]/x", "postgres://postgres@0.0.0.0/x", "postgres://postgres@:5432/x", "postgres:///x?host=/tmp",
		"postgres://postgres@db.example.com,127.0.0.1/x", "postgres://postgres@%2Fvar%2Frun%2Fpostgresql/x",
		"postgres://postgres@db.example.com/x?host=127.0.0.1", "postgres://postgres@db.example.com/x?hostaddr=127.0.0.1",
		"postgres://postgres@db.example.com/x?service=s", "postgres://postgres@db.example.com/x?%68ost=127.0.0.1", "postgres://db.example.com/x?passfile=/etc/passwd",
	} {
		if cmd, err := ImportFrom(Postgres, true, c, bad); err == nil {
			t.Errorf("accepted %s: %v", bad, cmd.Env)
		}
	}
	for src, want := range map[string]string{
		"postgresql://a:p%40%2Fw@db.example.com:6432/my%20db":               "postgres://a:p%40%2Fw@db.example.com:6432/my%20db?",
		"postgres://a:b@1.2.3.4/x?sslmode=require&options=endpoint%3Da%20b": "postgres://a:b@1.2.3.4/x?options=endpoint%3Da%20b&sslmode=require&",
	} {
		cmd, err := ImportFrom(Postgres, true, c, src)
		if err != nil || !slices.Contains(cmd.Env, "SRC_URL="+want) {
			t.Errorf("%s: %v %v", src, cmd.Env, err)
		}
	}
	if _, err := ImportFrom(MySQL, true, c, "mysql://root@127.0.0.1/x"); err == nil {
		t.Error("mysql import from the server itself was accepted")
	}
}

// TestSuperuserSearchPath: no psql runs as the superuser of a shared server with
// the search_path of the tenant's database.
func TestSuperuserSearchPath(t *testing.T) {
	c := Credentials{Username: "u", Password: "p", DBName: "d", RootPass: "r"}
	cmds := map[string]Command{"version": VersionCommand(Postgres, true, c)}
	add := func(name string, cmd Command, err error) {
		if err != nil {
			t.Fatal(name, err)
		}
		cmds[name] = cmd
	}
	cmd, err := CreateLogical(Postgres, c, 5)
	add("create", cmd, err)
	cmd, err = DropLogical(Postgres, c)
	add("drop", cmd, err)
	cmd, err = Verify(Postgres, true, c, "s")
	add("verify", cmd, err)
	cmd, err = Stats(Postgres, true, c)
	add("stats", cmd, err)
	cmd, err = SetReadOnly(Postgres, true, c, true)
	add("readonly", cmd, err)
	cmd, err = CreateUser(Postgres, true, c, "x", "y", "readonly")
	add("user", cmd, err)
	cmd, err = DropUser(Postgres, true, c, "x")
	add("dropuser", cmd, err)
	cmd, err = SetPassword(Postgres, true, c, "x", "y")
	add("password", cmd, err)
	cmd, err = SetReadOnly(Postgres, true, c, false)
	add("readwrite", cmd, err)
	cmd, err = SetMainPassword(Postgres, true, c, "y")
	add("main password", cmd, err)
	cmds["extensions"], _ = Extensions(Postgres, true, c, false)
	cmds["available"], _ = Extensions(Postgres, true, c, true)
	for name, cmd := range cmds {
		if len(cmd.Env) == 0 || cmd.Env[0] != pgAdminEnv && cmd.Env[0] != pgAdminInDB {
			t.Errorf("%s does not pin the search_path: %v", name, cmd.Env)
		}
	}
	inv, _ := Inventory(Postgres, true, c)
	if slices.Contains(inv.Cmd, "postgres") {
		t.Errorf("the inventory reads the tenant's tables as the superuser: %v", inv.Cmd)
	}
}
