package main

// status: one table for this machine, or for every machine (section 4 of
// docs/design/fleet-subcommands.md).

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"sort"
	"strings"
	"sync"
	"text/tabwriter"
	"time"
)

// statusTimeout is how long `status --all` waits for one machine.
var statusTimeout = 15 * time.Second

const localMachine = "local"

// StatusRow is one row of `status` (and one element of `status --json`).
type StatusRow struct {
	Machine    string   `json:"machine"`
	Name       string   `json:"name,omitempty"`
	ID         string   `json:"id,omitempty"`
	Status     string   `json:"status"` // blocked | working | idle | exited | unreachable
	Source     string   `json:"source,omitempty"`
	Account    string   `json:"account,omitempty"`
	Clients    int      `json:"clients"`
	AgeSeconds int64    `json:"age_seconds"`
	Cmd        []string `json:"cmd,omitempty"`
	Error      string   `json:"error,omitempty"` // only on an unreachable row
}

var statusRank = map[string]int{"blocked": 0, "working": 1, "idle": 2, "exited": 3, "unreachable": 4}

// statusRows makes the rows of one machine from its sessions.
func statusRows(machine string, list []SessionInfo, now time.Time) []StatusRow {
	rows := make([]StatusRow, 0, len(list))
	for _, s := range list {
		st := s.Status
		if s.Exited {
			st = "exited"
		}
		rows = append(rows, StatusRow{
			Machine: machine, Name: s.Name, ID: s.ID, Status: st, Source: s.Source, Account: s.Account,
			Clients: s.Clients, AgeSeconds: int64(now.Sub(s.Created).Seconds()), Cmd: s.Cmd,
		})
	}
	return rows
}

func unreachableRow(machine string, err error) StatusRow {
	return StatusRow{Machine: machine, Status: "unreachable", Error: err.Error()}
}

// sortStatusRows orders rows: blocked, working, idle, exited, then
// unreachable. Ties keep the input order: this machine first, then
// machines.json, and each machine's sessions oldest first.
func sortStatusRows(rows []StatusRow) {
	sort.SliceStable(rows, func(i, j int) bool {
		ri, ok := statusRank[rows[i].Status]
		if !ok {
			ri = len(statusRank)
		}
		rj, ok := statusRank[rows[j].Status]
		if !ok {
			rj = len(statusRank)
		}
		return ri < rj
	})
}

func localStatus(ctx context.Context) ([]SessionInfo, error) {
	var list []SessionInfo
	if err := newClient().doCtx(ctx, "GET", "/v1/sessions", nil, &list); err != nil {
		return nil, err
	}
	return list, nil
}

// remoteStatus runs `ls --json` on a machine, with a timeout.
func remoteStatus(m Machine) ([]SessionInfo, error) {
	// the timeout also kills the ssh process
	ctx, cancel := context.WithTimeout(context.Background(), statusTimeout)
	defer cancel()
	type res struct {
		list []SessionInfo
		err  error
	}
	ch := make(chan res, 1)
	go func() {
		so, se, code, err := sshExec(ctx, m, []string{"ls", "--json"}, nil)
		if err != nil {
			ch <- res{nil, err}
			return
		}
		if code != 0 {
			ch <- res{nil, fmt.Errorf("ls exit %d: %s", code, firstLine(se, "no output"))}
			return
		}
		var list []SessionInfo
		if err := json.Unmarshal(so, &list); err != nil {
			ch <- res{nil, fmt.Errorf("bad ls output: %w", err)}
			return
		}
		ch <- res{list, nil}
	}()
	select {
	case r := <-ch:
		return r.list, r.err
	case <-ctx.Done():
		return nil, fmt.Errorf("no answer in %s", statusTimeout)
	}
}

// collectStatus gathers the rows. failed counts machines that gave an error.
func collectStatus(all bool, now time.Time) (rows []StatusRow, total, failed int, err error) {
	var machines []Machine
	if all {
		if machines, err = loadMachines(); err != nil {
			return nil, 0, 0, err
		}
	}
	perMachine := make([][]StatusRow, 1+len(machines))
	total = 1 + len(machines)
	var mu sync.Mutex
	var wg sync.WaitGroup
	set := func(i int, name string, list []SessionInfo, err error) {
		mu.Lock()
		defer mu.Unlock()
		if err != nil {
			failed++
			perMachine[i] = []StatusRow{unreachableRow(name, err)}
			return
		}
		perMachine[i] = statusRows(name, list, now)
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		ctx, cancel := context.WithTimeout(context.Background(), statusTimeout)
		defer cancel()
		list, err := localStatus(ctx)
		set(0, localMachine, list, err)
	}()
	for i, m := range machines {
		wg.Add(1)
		go func() {
			defer wg.Done()
			list, err := remoteStatus(m)
			set(i+1, m.Name, list, err)
		}()
	}
	wg.Wait()
	for _, r := range perMachine {
		rows = append(rows, r...)
	}
	sortStatusRows(rows)
	return rows, total, failed, nil
}

func cmdStatus(args []string) error {
	fl, pos := splitFlags(args, map[string]bool{"json": true, "all": true})
	fs := flag.NewFlagSet("status", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	all := fs.Bool("all", false, "include every machine")
	asJSON := fs.Bool("json", false, "JSON output")
	if err := fs.Parse(fl); err != nil {
		return err
	}
	if len(pos) != 0 {
		return errors.New("usage: fleet-central status [--all] [--json]")
	}
	rows, total, failed, err := collectStatus(*all, nowFn())
	if err != nil {
		return err
	}
	if *asJSON {
		if rows == nil {
			rows = []StatusRow{}
		}
		if err := printJSON(rows); err != nil {
			return err
		}
	} else {
		tw := tabwriter.NewWriter(outW, 0, 4, 2, ' ', 0)
		fmt.Fprintln(tw, "MACHINE\tNAME\tSTATUS\tSOURCE\tACCOUNT\tCLIENTS\tAGE\tCMD")
		for _, r := range rows {
			if r.Status == "unreachable" {
				fmt.Fprintf(tw, "%s\t-\t%s\t-\t-\t-\t-\t%s\n", r.Machine, r.Status, r.Error)
				continue
			}
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%d\t%s\t%s\n", r.Machine, r.Name, r.Status, dash(r.Source), dash(r.Account),
				r.Clients, (time.Duration(r.AgeSeconds) * time.Second).String(), strings.Join(r.Cmd, " "))
		}
		if err := tw.Flush(); err != nil {
			return err
		}
	}
	if failed == total {
		return errExit{Code: 1}
	}
	return nil
}
