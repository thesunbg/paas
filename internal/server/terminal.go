package server

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/nats-io/nats.go"

	"github.com/thesunbg/paas/internal/model"
	"github.com/thesunbg/paas/internal/proto"
	"github.com/thesunbg/paas/internal/store"
)

// Interactive terminal: the dashboard opens a WebSocket here and this control
// plane relays it to the instance's node over NATS (see proto.TermOpenRequest).
// Binary frames carry keystrokes (browser to container) and output (back);
// text frames carry JSON control messages: {cols, rows} from the browser,
// {exit} or {error} to it.

const (
	termMaxDuration  = 12 * time.Hour
	termWriteTimeout = 10 * time.Second
	maxUserTerms     = 10
)

// termCount counts the open terminals of each user.
type termCount struct {
	mu   sync.Mutex
	open map[string]int
}

func (c *termCount) take(user string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.open == nil {
		c.open = map[string]int{}
	}
	if c.open[user] >= maxUserTerms {
		return false
	}
	c.open[user]++
	return true
}

func (c *termCount) release(user string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.open[user]--; c.open[user] <= 0 {
		delete(c.open, user)
	}
}

// mayStill checks again what opened a long-lived connection: the credential and the
// role. A database error does not end it.
func (s *Server) mayStill(ctx context.Context, c credential, teamID, min string) bool {
	u, err := s.credentialUser(ctx, c)
	if err != nil {
		return !errors.Is(err, store.ErrNotFound)
	}
	if u.IsAdmin {
		return true
	}
	role, err := s.store.MemberRole(ctx, teamID, u.ID)
	if err != nil {
		return !errors.Is(err, store.ErrNotFound)
	}
	return teamID != s.systemTeamID && roleRank[role] >= roleRank[min]
}

// GET /api/v1/services/{id}/terminal?instance=<container>&cols=&rows= (WebSocket)
func (s *Server) handleTerminal(w http.ResponseWriter, r *http.Request) {
	svc, p := s.serviceFor(w, r, "developer")
	if svc == nil {
		return
	}
	q := r.URL.Query()
	var target *store.Instance
	for _, inst := range s.instancesOf(r.Context(), svc.ID) {
		if inst.Status == model.InstRunning && (q.Get("instance") == "" || inst.ContainerID == q.Get("instance")) {
			target = &inst
			break
		}
	}
	if target == nil {
		writeError(w, 400, "no running instance")
		return
	}
	me := currentUser(r)
	if !s.terms.take(me.ID) {
		writeError(w, 429, "too many terminals are open; close one first")
		return
	}
	defer s.terms.release(me.ID)
	cred, _ := r.Context().Value(sessionKey).(credential)
	cols, _ := strconv.Atoi(q.Get("cols"))
	rows, _ := strconv.Atoi(q.Get("rows"))
	// Accept checks that the Origin is this host, so another site cannot open a
	// terminal with the user's session cookie.
	ws, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	ws.SetReadLimit(1 << 20)
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), termMaxDuration)
	defer cancel()
	// A browser that stops reading must not keep output in memory here.
	write := func(typ websocket.MessageType, data []byte) error {
		wctx, cancel := context.WithTimeout(ctx, termWriteTimeout)
		defer cancel()
		return ws.Write(wctx, typ, data)
	}
	fail := func(msg string) {
		b, _ := json.Marshal(map[string]string{"error": msg})
		_ = write(websocket.MessageText, b)
		_ = ws.Close(websocket.StatusNormalClosure, "")
	}

	b := make([]byte, 16)
	_, _ = rand.Read(b)
	sid := hex.EncodeToString(b)
	node := target.NodeID

	// Subscribe before opening, so the first prompt is not lost.
	out := make(chan *nats.Msg, 1024)
	outSub, err := s.nc.ChanSubscribe(proto.TermOutSubject(node, sid), out)
	if err != nil {
		fail(err.Error())
		return
	}
	defer outSub.Unsubscribe()
	exit := make(chan *nats.Msg, 1)
	exitSub, err := s.nc.ChanSubscribe(proto.TermExitSubject(node, sid), exit)
	if err != nil {
		fail(err.Error())
		return
	}
	defer exitSub.Unsubscribe()
	_ = outSub.SetPendingLimits(-1, 16<<20)

	var rep proto.GenericReply
	err = s.requestAgent(ctx, node, proto.CmdTermOpen, proto.TermOpenRequest{SessionID: sid, ContainerID: target.ContainerID, Cols: cols, Rows: rows}, &rep, 30*time.Second)
	if err == nil && rep.Error != "" {
		err = errors.New(rep.Error)
	}
	if err != nil {
		fail("could not open a terminal: " + err.Error())
		return
	}
	u := currentUser(r)
	s.store.Audit(r.Context(), &u.ID, &p.TeamID, "service.terminal", svc.Slug+" "+target.ContainerID)
	slog.Info("terminal", "user", u.Email, "service", svc.Slug, "container", target.ContainerID)
	ctl := func(c proto.TermCtl) {
		b, _ := json.Marshal(c)
		_ = s.nc.Publish(proto.TermCtlSubject(node, sid), b)
	}
	defer ctl(proto.TermCtl{Close: true})

	// Browser to container.
	readDone := make(chan struct{})
	go func() {
		defer close(readDone)
		for {
			typ, data, err := ws.Read(ctx)
			if err != nil {
				return
			}
			if typ == websocket.MessageBinary {
				_ = s.nc.Publish(proto.TermInSubject(node, sid), data)
				continue
			}
			var c proto.TermCtl
			if json.Unmarshal(data, &c) == nil && c.Cols > 0 && c.Rows > 0 {
				ctl(proto.TermCtl{Cols: c.Cols, Rows: c.Rows})
			}
		}
	}()

	// Container to browser, with a keep-alive towards the agent.
	ping := time.NewTicker(proto.TermIdleTimeout / 3)
	defer ping.Stop()
	for {
		select {
		case m := <-out:
			if err := write(websocket.MessageBinary, m.Data); err != nil {
				return
			}
		case m := <-exit:
			// Drain what was sent before the exit notice.
			for len(out) > 0 {
				if write(websocket.MessageBinary, (<-out).Data) != nil {
					return
				}
			}
			_ = write(websocket.MessageText, m.Data)
			_ = ws.Close(websocket.StatusNormalClosure, "")
			return
		case <-ping.C:
			if !s.mayStill(ctx, cred, p.TeamID, "developer") {
				fail("your access ended")
				return
			}
			ctl(proto.TermCtl{Ping: true})
		case <-readDone:
			return
		case <-ctx.Done():
			fail("the terminal was open for too long")
			return
		}
	}
}
