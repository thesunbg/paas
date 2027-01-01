package bus

import (
	"testing"

	"github.com/nats-io/nats.go"
)

func TestReplyOK(t *testing.T) {
	const a, b = "11111111-1111-1111-1111-111111111111", "22222222-2222-2222-2222-222222222222"
	for _, c := range []struct {
		subject, reply string
		want           bool
	}{
		{"paas.node." + a + ".heartbeat", "_INBOX." + a + ".x.y", true},
		{"paas.node." + a + ".heartbeat", "_INBOX.QXWnuid22chars.y", true}, // the control plane's own agent
		{"paas.node." + a + ".heartbeat", "_INBOX." + b + ".x", false},
		{"paas.node." + a + ".heartbeat", "paas.node." + b + ".heartbeat", false},
		{"paas.proxy.routes.get", "paas.agent." + b + ".rollback", false},
		{"paas.proxy.routes.get", "_INBOX." + a + ".x", true},
		{"paas.proxy.routes.get", "", false},
	} {
		if got := ReplyOK(&nats.Msg{Subject: c.subject, Reply: c.reply}); got != c.want {
			t.Errorf("%s -> %s: %v", c.subject, c.reply, got)
		}
	}
}
