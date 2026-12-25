package databases

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

func mongosh(user, pass, js string) Command {
	return Command{Cmd: []string{"mongosh", "--quiet", "-u", user, "-p", pass, "--authenticationDatabase", "admin", "--eval", js}}
}

// A new main password works at once, the old one and the sessions opened with it end.
func TestDockerMainPassword(t *testing.T) {
	for _, img := range [][2]string{{Postgres, "17"}, {MySQL, "8.4"}, {MariaDB, "10.6"}, {MariaDB, "11.8"}} {
		for _, shared := range []bool{true, false} {
			engine := img[0]
			t.Run(fmt.Sprintf("%s%s shared=%v", engine, img[1], shared), func(t *testing.T) {
				t.Parallel()
				c := Credentials{DBName: "app", Username: "app", Password: "oldpw"}
				if shared {
					c.RootPass = "rootpw"
				}
				s := startServerMode(t, engine, img[1], shared, c)
				if shared {
					s.must(CreateLogical(engine, c, 20))
				}
				login := func(user, pass, q string) Command { // over the network, where the password counts
					if engine == Postgres {
						return Command{Cmd: []string{"psql", "-h", s.ip, "-U", user, "-d", "app", "-c", q}, Env: []string{"PGPASSWORD=" + pass}}
					}
					return Command{Cmd: myFamilies[engine].cmd("-h"+s.ip, "-u"+user, "-e", q, "app"), Env: []string{"MYSQL_PWD=" + pass}}
				}
				s.must(login("app", "oldpw", "SELECT 1"), nil)
				sleep := "SELECT SLEEP(20)"
				if engine == Postgres {
					sleep = "SELECT pg_sleep(20)"
				}
				open := make(chan time.Duration, 1)
				go func() {
					start := time.Now()
					_, _ = s.run(login("app", "oldpw", sleep), "")
					open <- time.Since(start)
				}()
				time.Sleep(2 * time.Second)
				s.must(SetMainPassword(engine, shared, c, "newpw"))
				if d := <-open; d > 15*time.Second {
					t.Errorf("an open session went on for %s", d)
				}
				if _, err := s.run(login("app", "oldpw", "SELECT 1"), ""); err == nil {
					t.Error("the old password still works")
				}
				s.must(login("app", "newpw", "SELECT 1"), nil)
				if _, ok := myFamilies[engine]; ok && !shared {
					if _, err := s.run(login("root", "oldpw", "SELECT 1"), ""); err == nil {
						t.Error("root keeps the old password")
					}
				}
				// Everything else runs with the new one.
				c.Password = "newpw"
				s.must(Stats(engine, shared, c))
				s.must(SetReadOnly(engine, shared, c, true))
				s.must(SetReadOnly(engine, shared, c, false))
				bak, _, _ := Backup(engine, shared, c)
				s.must(bak, nil)
			})
		}
	}
}

func TestDockerMongoPassword(t *testing.T) {
	c := Credentials{DBName: "app", Username: "app", Password: "oldpw"}
	s := startServerMode(t, Mongo, "7.0", false, c)
	s.must(mongosh("app", "oldpw", "db.getSiblingDB('app').t.insertOne({a: 1})"), nil)
	bak, _, _ := Backup(Mongo, false, c)
	dump := s.must(bak, nil)
	s.must(SetMainPassword(Mongo, false, c, "newpw"))
	if _, err := s.run(mongosh("app", "oldpw", "db.stats()"), ""); err == nil {
		t.Error("the old password still works")
	}
	c.Password = "newpw"
	s.must(mongosh("app", "newpw", "db.getSiblingDB('app').t.insertOne({a: 2})"), nil)
	// A backup from before the change does not bring the old password back.
	res, _ := Restore(Mongo, false, c, false)
	if _, err := s.run(res, dump); err != nil {
		t.Fatal(err)
	}
	if n := s.must(mongosh("app", "newpw", "db.getSiblingDB('app').t.countDocuments()"), nil); strings.TrimSpace(n) != "1" {
		t.Errorf("%s documents after the restore", n)
	}
}

// A session that holds a lock on a table makes the dump fail, not wait.
func TestDockerDumpLockWait(t *testing.T) {
	c := Credentials{DBName: "app", Username: "app", Password: "apw", RootPass: "rootpw"}
	for _, img := range [][2]string{{Postgres, "17"}, {MySQL, "8.4"}, {MariaDB, "10.6"}, {MariaDB, "11.8"}} {
		engine := img[0]
		t.Run(engine+img[1], func(t *testing.T) {
			t.Parallel()
			s := startServer(t, engine, img[1], c)
			s.must(CreateLogical(engine, c, 20))
			run := func(q string) error {
				cmd := Command{Cmd: []string{"psql", "-U", "app", "-d", "app"}, Stdin: q}
				if f, ok := myFamilies[engine]; ok {
					cmd = Command{Cmd: f.cmd("-h127.0.0.1", "-uapp", "app"), Env: []string{"MYSQL_PWD=apw"}, Stdin: q}
				}
				_, err := s.run(cmd, "")
				return err
			}
			if err := run("CREATE TABLE t (a int);"); err != nil {
				t.Fatal(err)
			}
			q := "BEGIN; LOCK TABLE t IN ACCESS EXCLUSIVE MODE; SELECT pg_sleep(100);"
			if engine != Postgres {
				q = "LOCK TABLES t WRITE; SELECT SLEEP(100);"
			}
			go run(q)
			time.Sleep(2 * time.Second)
			bak, _, _ := Backup(engine, true, c)
			start := time.Now()
			if _, err := s.run(bak, ""); err == nil {
				t.Error("the dump worked")
			}
			if d := time.Since(start); d < 50*time.Second || d > 85*time.Second {
				t.Errorf("the dump failed after %s", d)
			}
			if f, ok := myFamilies[engine]; ok {
				if v := s.must(Command{Cmd: f.cmd("-uroot", "-N", "-e", "SELECT @@global.lock_wait_timeout"), Env: []string{"MYSQL_PWD=rootpw"}}, nil); strings.TrimSpace(v) == "60" {
					t.Error("the server keeps the short timeout")
				}
			}
		})
	}
}

// A standby reconnects after the password of its primary changed.
func TestDockerStandbyPassword(t *testing.T) {
	c := Credentials{DBName: "app", Username: "app", Password: "oldpw"}
	p := startServerMode(t, Postgres, "17", false, c)
	p.sh(`echo "host replication all all scram-sha-256" >> "$PGDATA/pg_hba.conf"; psql -U app -d postgres -c "SELECT pg_reload_conf()"`)
	id := docker(t, "run", "-d", "-e", "PGPASSWORD=oldpw", "-e", "PGDATA=/var/lib/postgresql/data/pgdata", "docker.io/library/postgres:17", "bash", "-c",
		`mkdir -p $PGDATA && chmod 700 $PGDATA && chown postgres $PGDATA && gosu postgres pg_basebackup -h `+p.ip+` -U app -D $PGDATA -X stream -R -c fast && unset PGPASSWORD && exec gosu postgres postgres -c max_connections=150`)
	r := &dockerServer{t: t, id: id}
	t.Cleanup(func() { docker(t, "rm", "-fv", id) })
	streaming := func() bool {
		for range 40 {
			up, _ := r.run(Command{Cmd: []string{"psql", "-U", "app", "-d", "postgres", "-Atc", "SELECT pg_is_in_recovery()"}}, "")
			out, _ := p.run(Command{Cmd: []string{"psql", "-U", "app", "-d", "postgres", "-Atc", "SELECT count(*) FROM pg_stat_replication WHERE state = 'streaming'"}}, "")
			if strings.TrimSpace(up) == "t" && strings.TrimSpace(out) == "1" {
				return true
			}
			time.Sleep(time.Second)
		}
		return false
	}
	if !streaming() {
		t.Fatal("the standby does not stream: ", docker(t, "logs", "--tail", "20", id))
	}
	p.must(SetMainPassword(Postgres, false, c, "newpw"))
	r.must(StandbyPassword(c, "newpw"), nil)
	p.sh(`psql -U app -d postgres -c "SELECT pg_terminate_backend(pid) FROM pg_stat_replication"`)
	time.Sleep(3 * time.Second)
	if !streaming() {
		t.Error("the standby does not reconnect: ", docker(t, "logs", "--tail", "20", id))
	}
	if conf := r.sh(`cat "$PGDATA/postgresql.auto.conf"`); strings.Contains(conf, "oldpw") && !strings.Contains(conf, "newpw") {
		t.Errorf("connection of the standby:\n%s", conf)
	}
}
