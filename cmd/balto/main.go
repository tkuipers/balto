// Command balto runs the Balto server, its workers and the operator's commands.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"balto/internal/client"
	"balto/internal/server"
)

const usage = `Usage:
  balto serve [--listen 127.0.0.1:7117]     run the server
  balto worker add NAME                     register a worker and print its token
  balto worker revoke NAME                  cancel a worker's token
  balto worker --config FILE                run a worker
  balto project create NAME
  balto plan PROJECT                        talk to the planner; leave and come back any time
  balto plan PROJECT --say TEXT             say one thing, and wait for the answer
  balto plan PROJECT --spec [--json]        the spec as it stands
  balto plan PROJECT --set-spec FILE        replace it with your own version
  balto plan PROJECT --sign-off             sign it off, and hand it over
  balto plan PROJECT --from FILE [--yes]    start from a spec that is already written
  balto plan PROJECT --run N | --new        which run to change, if several are in progress
  balto plan PROJECT --abandon
  balto changes PROJECT [--json]            what the analyst made of your last change
  balto needs [--json]                      everything waiting for you
  balto run pause|resume|stop|cancel RUN
  balto status [--json]
  balto piece ID [--json]                   one piece and everything that happened to it
  balto piece retry ID [GUIDANCE]           let a stuck piece try again

Environment:
  BALTO_DATABASE_URL   Postgres to use; without it, one is started in Docker
  BALTO_WORKER_TOKEN   the worker's token, if it is not in the worker's file
  BALTO_SOCKET         where the operator's socket is
`

var errUsage = errors.New("usage")

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	err := run(ctx, os.Args[1:], os.Stdout)
	if errors.Is(err, errUsage) {
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "balto:", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string, out io.Writer) error {
	if len(args) == 0 {
		return errUsage
	}
	cmd, args := args[0], args[1:]
	switch cmd {
	case "serve":
		f := flag.NewFlagSet("serve", flag.ContinueOnError)
		listen := f.String("listen", "127.0.0.1:7117", "address for workers")
		if f.Parse(args) != nil || f.NArg() > 0 {
			return errUsage
		}
		return serve(ctx, *listen)
	case "worker":
		if len(args) == 2 && args[0] == "add" {
			var r server.TokenReply
			if err := op(ctx, "/op/worker/add", server.NameRequest{Name: args[1]}, &r); err != nil {
				return err
			}
			fmt.Fprintln(out, r.Token)
			return nil
		}
		if len(args) == 2 && args[0] == "revoke" {
			return op(ctx, "/op/worker/revoke", server.NameRequest{Name: args[1]}, &server.Empty{})
		}
		f := flag.NewFlagSet("worker", flag.ContinueOnError)
		config := f.String("config", "", "the worker's configuration file")
		if f.Parse(args) != nil || f.NArg() > 0 || *config == "" {
			return errUsage
		}
		return runWorker(ctx, *config)
	case "project":
		if len(args) != 2 || args[0] != "create" {
			return errUsage
		}
		return op(ctx, "/op/project/create", server.NameRequest{Name: args[1]}, &server.IDReply{})
	case "plan":
		return plan(ctx, args, stdin, out)
	case "changes":
		return changes(ctx, args, out)
	case "needs":
		return needs(ctx, args, out)
	case "run":
		return runCommand(ctx, args)
	case "status":
		return status(ctx, args, out)
	case "piece":
		return piece(ctx, args, out)
	case "help", "-h", "--help":
		fmt.Fprint(out, usage)
		return nil
	}
	return errUsage
}

func op(ctx context.Context, path string, in, out any) error {
	sock := socketPath()
	err := client.Socket(sock).Call(ctx, path, in, out)
	var refused *server.Error
	if err != nil && !errors.As(err, &refused) {
		return fmt.Errorf("cannot reach the server at %s; is balto serve running? (%w)", sock, err)
	}
	return err
}

func readJSON(path string, v any) error {
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	d := json.NewDecoder(bytes.NewReader(b))
	d.DisallowUnknownFields()
	if err := d.Decode(v); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	return nil
}

func runCommand(ctx context.Context, args []string) error {
	if len(args) != 2 {
		return errUsage
	}
	id, err := strconv.ParseInt(args[1], 10, 64)
	if err != nil {
		return errUsage
	}
	return op(ctx, "/op/run/set", server.RunRequest{Run: id, Action: args[0]}, &server.Empty{})
}

// wantJSON takes --json out of the arguments, wherever it is.
func wantJSON(args []string) (rest []string, yes bool) {
	for _, a := range args {
		if a == "--json" {
			yes = true
		} else {
			rest = append(rest, a)
		}
	}
	return
}

func printJSON(out io.Writer, v any) error {
	e := json.NewEncoder(out)
	e.SetIndent("", "  ")
	return e.Encode(v)
}

// clean drops control characters, so that text written by an agent cannot affect the terminal.
func clean(s string) string {
	return strings.Map(func(r rune) rune {
		if r < ' ' || (r >= 0x7f && r < 0xa0) {
			return ' '
		}
		return r
	}, s)
}

func status(ctx context.Context, args []string, out io.Writer) error {
	args, asJSON := wantJSON(args)
	if len(args) > 0 {
		return errUsage
	}
	var st server.Status
	if err := op(ctx, "/op/status", server.Empty{}, &st); err != nil {
		return err
	}
	if asJSON {
		return printJSON(out, st)
	}
	if len(st.Pieces) == 0 {
		fmt.Fprintln(out, "No runs yet.")
	}
	for _, p := range st.Pieces {
		fmt.Fprintf(out, "%s  run %d (%s)  piece %d  %s  %s\n", clean(p.Project), p.Run, p.Status, p.Piece, p.State, clean(p.Title))
		for _, w := range p.Working {
			fmt.Fprintf(out, "    working: %s\n", clean(w))
		}
		for _, w := range p.Waiting {
			fmt.Fprintf(out, "    waiting: %s\n", w)
		}
		if p.Reason != "" {
			fmt.Fprintf(out, "    stuck: %s\n", clean(p.Reason))
		}
	}
	fmt.Fprintln(out)
	for _, w := range st.Workers {
		state := "not connected"
		if w.Revoked {
			state = "revoked"
		} else if w.Live {
			state = "connected"
		}
		fmt.Fprintf(out, "worker %s: %s  %s\n", clean(w.Name), state, clean(strings.Join(w.Models, ", ")))
	}
	return nil
}

func piece(ctx context.Context, args []string, out io.Writer) error {
	if len(args) >= 2 && args[0] == "retry" {
		id, err := strconv.ParseInt(args[1], 10, 64)
		if err != nil {
			return errUsage
		}
		return op(ctx, "/op/piece/retry", server.PieceRequest{Piece: id, Guidance: strings.Join(args[2:], " ")}, &server.Empty{})
	}
	args, asJSON := wantJSON(args)
	if len(args) != 1 {
		return errUsage
	}
	id, err := strconv.ParseInt(args[0], 10, 64)
	if err != nil {
		return errUsage
	}
	var d server.PieceDetail
	if err := op(ctx, "/op/piece", server.PieceRequest{Piece: id}, &d); err != nil {
		return err
	}
	if asJSON {
		return printJSON(out, d)
	}
	fmt.Fprintf(out, "piece %d: %s\n%s (run %d, %s)\n\n", d.ID, clean(d.Spec.Title), d.State, d.Run, d.RunStatus)
	for _, r := range d.Spec.Requirements {
		how := ""
		if d.Facts != nil {
			for _, f := range d.Facts.Requirements {
				if f.Number == r.Number {
					how = "  [" + f.How + "]"
				}
			}
		}
		fmt.Fprintf(out, "  %d. %s%s\n", r.Number, clean(r.Text), how)
	}
	for role, n := range d.Failed {
		fmt.Fprintf(out, "\n  failed attempts by %s: %d", role, n)
	}
	if d.Description != nil {
		fmt.Fprintf(out, "\n  %s\n  %s\n  solution: %s\n", clean(d.Description.Summary), clean(d.Description.Body), d.Solution)
	}
	fmt.Fprintln(out)
	for _, t := range d.History {
		line := fmt.Sprintf("%s  %s", t.At.Local().Format(time.DateTime), strings.ReplaceAll(t.Event, "_", " "))
		if t.From != t.To {
			line += " -> " + t.To
		}
		if t.Model != "" {
			line += "  (" + t.Model + ")"
		}
		fmt.Fprintln(out, clean(line))
		reason := t.Reason
		if t.Detail != "" {
			reason = t.Detail
		}
		if reason != "" {
			fmt.Fprintln(out, "    "+clean(reason))
		}
	}
	return nil
}
