// fakerex is a stand-in for Rex: a WebSocket server that accepts the
// fleet-central uplink, prints events/output, and lets you type commands.
//
//	go run ./examples/fakerex -addr 127.0.0.1:9000
//	fleet-central serve --rex ws://127.0.0.1:9000/agents
//
// Then type lines on fakerex's stdin, e.g.
//
//	spawn bash
//	send bash-1 echo hi from rex
//	text bash-1
//	keys bash-1 ctrl+c
//	raw {"type":"list","req":"x"}
package main

import (
	"bufio"
	"encoding/base64"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"strings"
	"sync"

	"github.com/MikeChongCan/fleet-central/internal/ws"
)

func main() {
	addr := flag.String("addr", "127.0.0.1:9000", "listen address")
	quiet := flag.Bool("quiet-output", false, "don't print raw output chunks")
	flag.Parse()

	var mu sync.Mutex
	var cur *ws.Conn
	seq := 0

	http.HandleFunc("/agents", func(w http.ResponseWriter, r *http.Request) {
		log.Printf("uplink from %s auth=%q", r.RemoteAddr, r.Header.Get("Authorization"))
		c, err := ws.Upgrade(w, r)
		if err != nil {
			return
		}
		mu.Lock()
		cur = c
		mu.Unlock()
		for {
			_, data, err := c.ReadMessage()
			if err != nil {
				log.Printf("uplink closed: %v", err)
				return
			}
			var m map[string]any
			_ = json.Unmarshal(data, &m)
			switch m["type"] {
			case "output":
				if !*quiet {
					b, _ := base64.StdEncoding.DecodeString(fmt.Sprint(m["data_b64"]))
					fmt.Printf("[out %v @%v] %q\n", m["id"], m["offset"], b)
				}
			default:
				fmt.Printf("[%v] %s\n", m["type"], data)
			}
		}
	})
	go func() { log.Fatal(http.ListenAndServe(*addr, nil)) }()
	log.Printf("fake Rex on ws://%s/agents", *addr)

	sc := bufio.NewScanner(os.Stdin)
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		if len(f) == 0 {
			continue
		}
		seq++
		req := fmt.Sprintf("r%d", seq)
		var cmd any
		switch f[0] {
		case "spawn":
			cmd = map[string]any{"type": "spawn", "req": req, "spawn": map[string]any{"cmd": f[1:]}}
		case "send":
			cmd = map[string]any{"type": "input", "req": req, "id": f[1], "text": strings.Join(f[2:], " "), "submit": true}
		case "keys":
			cmd = map[string]any{"type": "input", "req": req, "id": f[1], "keys": f[2:]}
		case "text":
			cmd = map[string]any{"type": "text", "req": req, "id": f[1], "lines": 30}
		case "list":
			cmd = map[string]any{"type": "list", "req": req}
		case "kill":
			cmd = map[string]any{"type": "kill", "req": req, "id": f[1]}
		case "raw":
			cmd = json.RawMessage(strings.TrimPrefix(sc.Text(), "raw "))
		default:
			fmt.Println("commands: spawn CMD.. | send NAME TEXT | keys NAME k.. | text NAME | list | kill NAME | raw JSON")
			continue
		}
		b, _ := json.Marshal(cmd)
		mu.Lock()
		c := cur
		mu.Unlock()
		if c == nil {
			fmt.Println("no uplink connected yet")
			continue
		}
		_ = c.WriteText(b)
	}
	// stdin closed (e.g. run in the background): keep serving the uplink.
	select {}
}
