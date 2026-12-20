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
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/charmbracelet/x/term"

	"balto/internal/claude"
	"balto/internal/client"
	"balto/internal/server"
	"balto/internal/tui"
)

const usage = `Usage:
  balto                                     in a repository: start what is needed, and open the screen
  balto up                                  the same without the screen; prints the project's name
  balto down                                stop the server and the worker that this started
  balto serve [--listen 127.0.0.1:7117]     run the server
  balto worker add NAME                     register a worker and print its token
  balto worker revoke NAME                  cancel a worker's token
  balto worker --config FILE                run a worker
  balto project create NAME                 for toy work
  balto project create NAME --repo PATH [--trunk main] [--budget DOLLARS]
                                            for a repository
  balto project budget NAME DOLLARS         the most it may spend, at API prices; 0 for no limit
  balto trust PROJECT                       trust its code although its check found concerns
  balto plan PROJECT                        talk to the planner; leave and come back any time
  balto plan PROJECT --say TEXT             say one thing, and wait for the answer
  balto plan PROJECT --spec [--json]        the spec as it stands
  balto plan PROJECT --set-spec FILE        replace it with your own version
  balto plan PROJECT --sign-off             sign it off, and hand it over
  balto plan PROJECT --from FILE [--yes]    start from a spec that is already written; --yes: build it without asking you
  balto plan PROJECT --run N | --new        which run to change, if several are in progress
  balto plan PROJECT --abandon
  balto changes PROJECT [--json]            what the analyst made of your last change
  balto needs [--json]                      everything waiting for you
  balto run pause|resume|stop|cancel RUN
  balto run allow RUN N                     let a run have N more agent runs
  balto usage [--json]                      what the agents have used
  balto status [--json]
  balto tree RUN [--json]                   every piece of a run, and its state
  balto piece ID [--json]                   one piece and everything that happened to it
  balto piece retry ID [GUIDANCE]           let a stuck piece try again

Environment:
  XDG_DATA_HOME        the folder that holds balto/balto.db, Balto's state; ~/.local/share by default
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
		if !term.IsTerminal(os.Stdin.Fd()) || !term.IsTerminal(os.Stdout.Fd()) {
			return errUsage
		}
		_, note, err := up(ctx, os.Stderr)
		if err != nil {
			return err
		}
		if err := tui.Run(ctx, client.Socket(socketPath())); err != nil || note == "" {
			return err
		}
		fmt.Fprintln(os.Stderr, "balto: "+note)
		return nil
	}
	cmd, args := args[0], args[1:]
	switch cmd {
	case "up":
		if len(args) > 0 {
			return errUsage
		}
		project, note, err := up(ctx, os.Stderr)
		if err != nil {
			return err
		}
		if project == "" {
			return errors.New(note)
		}
		fmt.Fprintln(out, project)
		return nil
	case "down":
		if len(args) > 0 {
			return errUsage
		}
		return down(out)
	case "serve":
		f := flag.NewFlagSet("serve", flag.ContinueOnError)
		listen := f.String("listen", listenAddr(), "address for workers")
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
		return project(ctx, args)
	case "usage":
		return usageCommand(ctx, args, out)
	case "agent-tools": // started by an agent, not by the user
		if len(args) != 1 {
			return errUsage
		}
		return claude.Bridge(args[0], os.Stdin, out)
	case "plan":
		return plan(ctx, args, stdin, out)
	case "changes":
		return changes(ctx, args, out)
	case "needs":
		return needs(ctx, args, out)
	case "trust":
		if len(args) != 1 {
			return errUsage
		}
		return op(ctx, "/op/project/trust", server.NameRequest{Name: args[0]}, &server.Empty{})
	case "run":
		return runCommand(ctx, args)
	case "status":
		return status(ctx, args, out)
	case "piece":
		return piece(ctx, args, out)
	case "tree":
		return tree(ctx, args, out)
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

func project(ctx context.Context, args []string) error {
	if len(args) == 3 && args[0] == "budget" {
		usd, err := strconv.ParseFloat(strings.TrimPrefix(args[2], "$"), 64)
		if err != nil {
			return errUsage
		}
		return op(ctx, "/op/project/budget", server.ProjectRequest{Name: args[1], Budget: usd}, &server.Empty{})
	}
	if len(args) < 2 || args[0] != "create" {
		return errUsage
	}
	q := server.ProjectRequest{Name: args[1]}
	f := flag.NewFlagSet("project", flag.ContinueOnError)
	f.SetOutput(io.Discard)
	f.StringVar(&q.Repo, "repo", "", "")
	f.StringVar(&q.Trunk, "trunk", "main", "")
	f.Float64Var(&q.Budget, "budget", 0, "")
	if f.Parse(args[2:]) != nil || f.NArg() > 0 || strings.HasPrefix(q.Name, "-") {
		return errUsage
	}
	// The server runs in another folder, so a path must be a full one.
	if q.Repo != "" && !strings.Contains(q.Repo, "://") && !strings.Contains(q.Repo, "@") {
		path, err := filepath.Abs(q.Repo)
		if err != nil {
			return err
		}
		q.Repo = path
	}
	return op(ctx, "/op/project/create", q, &server.IDReply{})
}

func usageCommand(ctx context.Context, args []string, out io.Writer) error {
	args, asJSON := wantJSON(args)
	if len(args) > 0 {
		return errUsage
	}
	var u server.Usage
	if err := op(ctx, "/op/usage", server.Empty{}, &u); err != nil {
		return err
	}
	if asJSON {
		return printJSON(out, u)
	}
	for _, b := range u.Budgets {
		fmt.Fprintf(out, "%s: $%.2f of its $%.2f budget\n", clean(b.Project), b.Spent, b.Budget)
	}
	for _, l := range u.Limits {
		names := []string{}
		for k := range l.Used {
			names = append(names, k)
		}
		slices.Sort(names)
		for _, k := range names {
			fmt.Fprintf(out, "%s: %.0f%% of the %s limit\n", clean(l.Worker), l.Used[k]*100, strings.ReplaceAll(k, "_", "-"))
		}
		if l.Paused != "" {
			fmt.Fprintf(out, "    paused: %s\n", clean(l.Paused))
		}
	}
	if len(u.Lines) == 0 {
		fmt.Fprintln(out, "No agent has run yet.")
		return nil
	}
	fmt.Fprintf(out, "\n%-12s %4s  %-18s %-22s %5s %9s %9s %9s\n", "project", "run", "duty", "model", "times", "read", "written", "API price")
	total := 0.0
	for _, l := range u.Lines {
		total += l.CostUSD
		fmt.Fprintf(out, "%-12s %4d  %-18s %-22s %5d %8dk %8dk %9s\n", clean(l.Project), l.Run, l.Duty, clean(l.Model), l.Times,
			(l.Input+l.Cached+500)/1000, (l.Output+500)/1000, fmt.Sprintf("$%.2f", l.CostUSD))
	}
	fmt.Fprintf(out, "\nAt API prices this would cost $%.2f. A subscription is not billed for it.\n", total)
	return nil
}

func runCommand(ctx context.Context, args []string) error {
	if len(args) == 3 && args[0] == "allow" {
		run, err1 := strconv.ParseInt(args[1], 10, 64)
		more, err2 := strconv.Atoi(args[2])
		if err1 != nil || err2 != nil {
			return errUsage
		}
		return op(ctx, "/op/run/allow", server.AllowRequest{Run: run, More: more}, &server.Empty{})
	}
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
			if w.Paused != "" {
				state = "paused, " + w.Paused
			}
		}
		fmt.Fprintf(out, "worker %s: %s  %s\n", clean(w.Name), state, clean(strings.Join(w.Models, ", ")))
	}
	return nil
}

func ids(of []int64) string {
	s := make([]string, len(of))
	for i, id := range of {
		s[i] = fmt.Sprint(id)
	}
	return strings.Join(s, ", ")
}

func afterText(after []int64) string {
	if len(after) == 0 {
		return ""
	}
	return "  (after " + ids(after) + ")"
}

func tree(ctx context.Context, args []string, out io.Writer) error {
	args, asJSON := wantJSON(args)
	if len(args) != 1 {
		return errUsage
	}
	run, err := strconv.ParseInt(args[0], 10, 64)
	if err != nil {
		return errUsage
	}
	var t server.TreeReply
	if err := op(ctx, "/op/tree", server.RunRequest{Run: run}, &t); err != nil {
		return err
	}
	if asJSON {
		return printJSON(out, t.Pieces)
	}
	for _, p := range t.Pieces {
		fmt.Fprintf(out, "%spiece %d  %s  %s%s\n", strings.Repeat("  ", p.Depth), p.Piece, p.State, clean(p.Title), afterText(p.After))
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
	fmt.Fprintf(out, "piece %d: %s\n%s (run %d, %s)\n", d.ID, clean(d.Spec.Title), d.State, d.Run, d.RunStatus)
	if d.Parent != nil {
		fmt.Fprintf(out, "part of piece %d\n", *d.Parent)
	}
	if len(d.After) > 0 {
		fmt.Fprintf(out, "after %s\n", ids(d.After))
	}
	if d.SplitReason != "" {
		fmt.Fprintf(out, "split, because %s\n", clean(d.SplitReason))
	}
	for _, p := range d.Pieces {
		fmt.Fprintf(out, "  piece %d  %s  %s%s\n", p.Piece, p.State, clean(p.Title), afterText(p.After))
	}
	fmt.Fprintln(out)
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
	if d.Commit != "" {
		fmt.Fprintf(out, "\n  landed as %s\n", d.Commit)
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
