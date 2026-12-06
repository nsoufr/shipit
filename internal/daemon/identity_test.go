package daemon

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strings"
	"testing"
)

func TestManagedIdentityIsSeparateFromHealth(t *testing.T) {
	cfg := layout(t)
	cfg.ServiceID = strings.Repeat("1a", 32)
	cancel, result := start(t, cfg)
	defer func() { cancel(); stopped(t, result) }()
	client := Client{RuntimeDir: cfg.RuntimeDir}
	identity, err := client.ServiceIdentity(t.Context())
	if err != nil || identity != (Identity{Version: 1, PID: os.Getpid(), ID: cfg.ServiceID}) {
		t.Fatalf("managed readiness identity = %+v, %v", identity, err)
	}
	health, err := client.Health(t.Context())
	if err != nil || health != (Health{Version: 1, Status: "ready"}) {
		t.Fatalf("managed health = %+v, %v", health, err)
	}
	for _, raw := range []string{
		`{"version":1,"method":"service.identity","params":{}}` + "\n",
		`{"version":1,"method":"service.identity","params":null}` + "\n",
	} {
		if reply := rawTracking(t, cfg, raw); string(reply) != `{"version":1,"error":"invalid_request"}`+"\n" {
			t.Fatalf("unsupported readiness parameters accepted: %s", reply)
		}
	}
}

func TestManagedIdentityRejectsInvalidProof(t *testing.T) {
	valid := strings.Repeat("a", 64)
	for _, reply := range []string{
		fmt.Sprintf(`{"version":2,"pid":426,"id":%q}`, valid),
		fmt.Sprintf(`{"version":1,"pid":1,"id":%q}`, valid),
		`{"version":1,"pid":426,"id":"wrong"}`,
		fmt.Sprintf(`{"version":1,"pid":426,"id":%q,"id":%q}`, valid, valid),
		`{"version":1,"status":"ready"}`,
	} {
		client, once := artifactFaultPeer(t, func(conn *net.UnixConn) error {
			request, err := bufio.NewReader(conn).ReadString('\n')
			if err != nil {
				return err
			}
			if request != `{"version":1,"method":"service.identity"}`+"\n" {
				return errors.New("unexpected readiness request")
			}
			_, err = io.WriteString(conn, reply+"\n")
			return err
		})
		got, err := client.ServiceIdentity(t.Context())
		once()
		if got != (Identity{}) || !errors.Is(err, ErrProtocol) {
			t.Fatalf("accepted invalid identity %s as %+v, %v", reply, got, err)
		}
	}
}
