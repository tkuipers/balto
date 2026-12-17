package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"balto/internal/server"
)

func show(ctx context.Context, project string) (c server.Conversation, err error) {
	err = op(ctx, "/op/plan/show", server.NameRequest{Name: project}, &c)
	return
}

// plan is the conversation with the planner.
func plan(ctx context.Context, args []string, in io.Reader, out io.Writer) error {
	if len(args) == 0 || strings.HasPrefix(args[0], "-") {
		return errUsage
	}
	project := args[0]
	f := flag.NewFlagSet("plan", flag.ContinueOnError)
	f.SetOutput(io.Discard)
	say := f.String("say", "", "say one thing, wait for the answer, and leave")
	spec := f.Bool("spec", false, "show the spec as it stands")
	asJSON := f.Bool("json", false, "print JSON")
	from := f.String("from", "", "start from a spec that is already written")
	yes := f.Bool("yes", false, "with --from: sign it off if nothing is unclear")
	set := f.String("set-spec", "", "replace the spec with your own version")
	signOff := f.Bool("sign-off", false, "sign off on the spec")
	version := f.Int("version", 0, "with --sign-off: the version you read")
	run := f.Int64("run", 0, "the run in progress to change")
	fresh := f.Bool("new", false, "this is not about the run in progress")
	abandon := f.Bool("abandon", false, "end the conversation without building anything")
	if f.Parse(args[1:]) != nil || f.NArg() > 0 {
		return errUsage
	}
	print := func() error {
		c, err := show(ctx, project)
		if err != nil {
			return err
		}
		if *asJSON {
			return printJSON(out, c)
		}
		printDraft(out, c)
		return nil
	}
	switch {
	case *spec:
		return print()
	case *abandon:
		return op(ctx, "/op/plan/abandon", server.NameRequest{Name: project}, &server.Empty{})
	case *signOff:
		return sign(ctx, project, *version, in, out)
	case *set != "":
		q := server.TalkRequest{Project: project, Spec: &server.Spec{}}
		if err := readJSON(*set, q.Spec); err != nil {
			return err
		}
		var r server.VersionReply
		if err := op(ctx, "/op/plan/edit", q, &r); err != nil {
			return err
		}
		fmt.Fprintf(out, "Saved as version %d.\n", r.Version)
		return nil
	}
	q := server.OpenRequest{Project: project, Run: *run, New: *fresh, Yes: *yes}
	if *from != "" {
		q.Spec = &server.Spec{}
		if err := readJSON(*from, q.Spec); err != nil {
			return err
		}
	}
	var opened server.OpenReply
	if err := op(ctx, "/op/plan/open", q, &opened); err != nil {
		return err
	}
	if *from != "" {
		fmt.Fprintln(out, "An auditor is reading it. See how it went with: balto plan "+project)
		return nil
	}
	if *say != "" {
		c, err := show(ctx, project)
		if err != nil {
			return err
		}
		if err := op(ctx, "/op/plan/say", server.TalkRequest{Project: project, Text: *say}, &server.Empty{}); err != nil {
			return err
		}
		heard := lastID(c)
		if c, err = waitForTurn(ctx, project, nil); err != nil {
			return err
		}
		if *asJSON {
			return printJSON(out, c)
		}
		printNew(out, c, heard, false)
		return nil
	}
	return talk(ctx, project, opened.Opened, in, out)
}

func lastID(c server.Conversation) int64 {
	if len(c.Messages) == 0 {
		return 0
	}
	return c.Messages[len(c.Messages)-1].ID
}

// printNew prints what was said since heard. mine includes the user's own words, which
// are worth showing only if they come from an earlier visit.
func printNew(out io.Writer, c server.Conversation, heard int64, mine bool) {
	for _, x := range c.Messages {
		if x.ID <= heard || (!mine && x.Author == "user") {
			continue
		}
		who := x.Author
		if who == "user" {
			who = "you"
		}
		for i, line := range strings.Split(x.Body, "\n") {
			if i > 0 {
				who = ""
			}
			fmt.Fprintf(out, "%8s  %s\n", who, clean(line))
		}
	}
}

func printDraft(out io.Writer, c server.Conversation) {
	d := c.Draft
	if d == nil {
		fmt.Fprintln(out, "There is no spec yet.")
		return
	}
	fmt.Fprintf(out, "%s  (version %d, by %s)\n", clean(d.Spec.Title), d.Version, map[string]string{"user": "you", "planner": "the planner"}[d.Author])
	for _, r := range d.Spec.Requirements {
		judged := ""
		if r.Judged {
			judged = "  [judged, not tested]"
		}
		fmt.Fprintf(out, "  %d. %s%s\n", r.Number, clean(r.Text), judged)
	}
	if d.Spec.OutOfScope != "" {
		fmt.Fprintf(out, "  Out of scope: %s\n", clean(d.Spec.OutOfScope))
	}
	for _, a := range d.Spec.Assumptions {
		fmt.Fprintf(out, "  Assumed: %s\n", clean(a))
	}
	switch {
	case d.Signed:
		fmt.Fprintln(out, "You signed this off.")
	case !d.Read:
		fmt.Fprintln(out, "No auditor has read this version yet.")
	case len(d.Findings) == 0:
		fmt.Fprintln(out, "An auditor read it and found nothing unclear.")
	default:
		fmt.Fprintln(out, "An auditor read it and found:")
		for _, f := range d.Findings {
			fmt.Fprintf(out, "  - requirement %d: %s\n", f.Requirement, clean(f.Problem))
		}
	}
}

// waitForTurn waits until Balto has nothing more to do before the user acts. tell is
// told who is being waited for, and what they are doing, each time that changes.
func waitForTurn(ctx context.Context, project string, tell func(what string)) (server.Conversation, error) {
	last := ""
	for {
		c, err := show(ctx, project)
		if err != nil {
			return c, err
		}
		if c.Waiting == "you" || c.Waiting == "nobody" {
			return c, nil
		}
		what := "waiting for the " + c.Waiting
		if c.Blocked != "" {
			what += ": " + c.Blocked
		} else if c.Doing != "" {
			what = "the " + c.Waiting + " is " + c.Doing
			if !strings.Contains(strings.SplitN(c.Doing, " ", 2)[0], "ing") {
				what = "the " + c.Waiting + ": " + c.Doing
			}
		}
		if tell != nil && what != last {
			tell(what)
			last = what
		}
		select {
		case <-ctx.Done():
			return c, ctx.Err()
		case <-time.After(200 * time.Millisecond):
		}
	}
}

// sign signs off on the version that the user is shown here, and no later one.
func sign(ctx context.Context, project string, version int, in io.Reader, out io.Writer) error {
	if version == 0 {
		c, err := show(ctx, project)
		if err != nil {
			return err
		}
		printDraft(out, c)
		if c.Draft == nil {
			return nil
		}
		fmt.Fprintf(out, "Sign off on version %d? [y/N] ", c.Draft.Version)
		answer, _ := bufio.NewReader(in).ReadString('\n')
		if !strings.EqualFold(strings.TrimSpace(answer), "y") {
			fmt.Fprintln(out, "Not signed off.")
			return nil
		}
		version = c.Draft.Version
	}
	return op(ctx, "/op/plan/signoff", server.TalkRequest{Project: project, Version: version}, &server.Empty{})
}

const talkHelp = `Say what you want. Or:
  /spec      show the spec as it stands
  /sign-off  sign off on it, and hand it over
  /leave     leave; the conversation is kept
`

// talk is the conversation itself. Leaving it changes nothing.
func talk(ctx context.Context, project string, opened bool, in io.Reader, out io.Writer) error {
	lines := make(chan string)
	go func() { // so that Ctrl-C works while nothing is being typed
		defer close(lines)
		s := bufio.NewScanner(in)
		s.Buffer(nil, 1<<20)
		for s.Scan() {
			select {
			case lines <- s.Text():
			case <-ctx.Done():
				return
			}
		}
	}()
	fmt.Fprint(out, talkHelp, "\n")
	if opened {
		fmt.Fprintln(out, "What do you want to build or change?")
	}
	var heard int64
	for first := true; ; first = false {
		c, err := waitForTurn(ctx, project, func(what string) { fmt.Fprintf(out, "          (%s)\n", clean(what)) })
		if errors.Is(err, context.Canceled) {
			return nil
		} else if err != nil {
			return err
		}
		printNew(out, c, heard, first)
		heard = lastID(c)
		if c.Waiting == "nobody" {
			fmt.Fprintln(out, "This conversation is over. Follow the work with: balto status")
			return nil
		}
		if c.State == "ready" {
			fmt.Fprintln(out, "          (an auditor found nothing unclear; /spec to read it, /sign-off when you are happy)")
		}
		fmt.Fprint(out, "> ")
		var line string
		var more bool
		select {
		case <-ctx.Done():
			fmt.Fprintln(out)
			return nil
		case line, more = <-lines:
		}
		switch line = strings.TrimSpace(line); {
		case !more || line == "/leave":
			fmt.Fprintln(out, "Continue any time with: balto plan "+project)
			return nil
		case line == "":
		case line == "/spec":
			printDraft(out, c)
		case line == "/sign-off":
			if c.Draft == nil {
				fmt.Fprintln(out, "There is no spec yet.")
				continue
			}
			printDraft(out, c)
			fmt.Fprintf(out, "Sign off on version %d? [y/N] ", c.Draft.Version)
			if answer := <-lines; strings.EqualFold(strings.TrimSpace(answer), "y") {
				err = op(ctx, "/op/plan/signoff", server.TalkRequest{Project: project, Version: c.Draft.Version}, &server.Empty{})
			}
		case strings.HasPrefix(line, "/"):
			fmt.Fprint(out, talkHelp)
		default:
			err = op(ctx, "/op/plan/say", server.TalkRequest{Project: project, Text: line}, &server.Empty{})
		}
		var refused *server.Error
		if errors.As(err, &refused) {
			fmt.Fprintln(out, "         ", refused.Message)
		} else if err != nil {
			return err
		}
	}
}

// changes shows what the analyst made of the last change to a project.
func changes(ctx context.Context, args []string, out io.Writer) error {
	args, asJSON := wantJSON(args)
	if len(args) != 1 {
		return errUsage
	}
	c, err := show(ctx, args[0])
	if err != nil {
		return err
	}
	if asJSON {
		return printJSON(out, c.Changes)
	}
	if c.Changes == nil {
		fmt.Fprintln(out, "The analyst has not listed any changes.")
		return nil
	}
	for _, i := range c.Changes.Items {
		line := fmt.Sprintf("  %-7s", i.Action)
		if i.Requirement != 0 && c.Draft != nil && i.Requirement <= len(c.Draft.Spec.Requirements) {
			line += fmt.Sprintf(" %q", c.Draft.Spec.Requirements[i.Requirement-1].Text)
		}
		if i.Piece != 0 {
			line += fmt.Sprintf(" (piece %d, requirement %d)", i.Piece, i.Existing)
		}
		if len(i.Paths) > 0 {
			line += " in " + strings.Join(i.Paths, ", ")
		}
		if i.Why != "" {
			line += ": " + i.Why
		}
		fmt.Fprintln(out, clean(line))
	}
	for _, x := range c.Changes.Clashes {
		fmt.Fprintln(out, clean(fmt.Sprintf("  clashes with piece %d, requirement %d: %s", x.Piece, x.Existing, x.Why)))
	}
	return nil
}

func needs(ctx context.Context, args []string, out io.Writer) error {
	args, asJSON := wantJSON(args)
	if len(args) > 0 {
		return errUsage
	}
	var r server.NeedsReply
	if err := op(ctx, "/op/needs", server.Empty{}, &r); err != nil {
		return err
	}
	if asJSON {
		return printJSON(out, r.Needs)
	}
	if len(r.Needs) == 0 {
		fmt.Fprintln(out, "Nothing needs you.")
	}
	for _, n := range r.Needs {
		where := n.Project
		if where != "" {
			where += ": "
		}
		fmt.Fprintf(out, "%s%s (since %s)\n    %s\n", clean(where), clean(n.What), n.Since.Local().Format(time.DateTime), n.Do)
	}
	return nil
}

var stdin io.Reader = os.Stdin
