package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"log"
	"net/http"
	"os"
	"time"

	"github.com/MikeChongCan/fleet-central/internal/ws"
)

// Rex uplink: fleet-central dials OUT to Rex over WebSocket and multiplexes every
// session on one connection. See README "Rex protocol".
//
//   proxy → Rex   {"type":"hello","host":..,"version":..,"sessions":[...]}
//                 {"type":"event","event":{type,session,time}}
//                 {"type":"output","id":"s1a2b3","offset":1234,"data_b64":"..."}
//                 {"type":"result","req":"r1","result":{...}} | {"type":"result","req":"r1","error":"..."}
//   Rex → proxy   any Cmd: {"type":"spawn","req":"r1","spawn":{"cmd":["claude"],"cwd":"~/x"}}
//                          {"type":"input","req":"r2","id":"claude-1","text":"fix the tests","submit":true}
//                          {"type":"subscribe_output","value":false}  (stop raw output streaming)

func runUplink(ctx context.Context, m *Manager, url, token string) {
	backoff := time.Second
	for ctx.Err() == nil {
		start := time.Now()
		err := uplinkOnce(ctx, m, url, token)
		log.Printf("rex uplink %s: disconnected: %v", url, err)
		if time.Since(start) > 30*time.Second {
			backoff = time.Second
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
		}
		if backoff < 30*time.Second {
			backoff *= 2
		}
	}
}

func uplinkOnce(ctx context.Context, m *Manager, url, token string) error {
	hdr := http.Header{}
	if token != "" {
		hdr.Set("Authorization", "Bearer "+token)
	}
	hdr.Set("X-Agentproxy-Version", version)
	conn, err := ws.DialURL(url, hdr)
	if err != nil {
		return err
	}
	defer conn.Close(1000, "")
	log.Printf("rex uplink %s: connected", url)

	evCh, unsubEv := m.SubscribeEvents()
	defer unsubEv()
	tapCh, unsubTap := m.Tap()
	defer unsubTap()

	send := func(v any) error {
		b, _ := json.Marshal(v)
		return conn.WriteText(b)
	}
	host, _ := os.Hostname()
	if err := send(map[string]any{"type": "hello", "host": host, "version": version, "sessions": m.List()}); err != nil {
		return err
	}

	streamOutput := true
	errc := make(chan error, 1)
	ctrl := make(chan bool, 1)
	go func() {
		for {
			_, data, err := conn.ReadMessage()
			if err != nil {
				errc <- err
				return
			}
			var c struct {
				Cmd
				Value *bool `json:"value,omitempty"`
			}
			if err := json.Unmarshal(data, &c); err != nil {
				_ = send(map[string]any{"type": "result", "error": "bad json: " + err.Error()})
				continue
			}
			if c.Type == "subscribe_output" {
				if c.Value != nil {
					ctrl <- *c.Value
				}
				continue
			}
			if c.Spawn != nil && c.Spawn.Origin == "" {
				c.Spawn.Origin = "rex"
			}
			go func(c Cmd) { // wait can block; never stall the reader
				res, err := m.Exec(c)
				out := map[string]any{"type": "result", "req": c.Req, "result": res}
				if err != nil {
					out["error"] = err.Error()
				}
				_ = send(out)
			}(c.Cmd)
		}
	}()

	ping := time.NewTicker(20 * time.Second)
	defer ping.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case err := <-errc:
			return err
		case v := <-ctrl:
			streamOutput = v
		case ev := <-evCh:
			if err := send(map[string]any{"type": "event", "event": ev}); err != nil {
				return err
			}
		case t := <-tapCh:
			if !streamOutput {
				continue
			}
			if err := send(map[string]any{"type": "output", "id": t.ID, "offset": t.Offset, "data_b64": base64.StdEncoding.EncodeToString(t.Data)}); err != nil {
				return err
			}
		case <-ping.C:
			if err := conn.Ping(); err != nil {
				return err
			}
		}
	}
}
