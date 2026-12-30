package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/aburan28/conductor/internal/domain"
)

// `conductor channel` — the coordination channels Conductor opens between two efforts that
// overlap, in place of refusing one of them.
//
// The verbs are deliberately few. A channel is not a chat client: it is a place to leave
// the two or three things the other side would otherwise have to rediscover, and the
// commands are shaped so that leaving one is a single line in a terminal an agent is
// already in.

func cmdChannel(ctx context.Context, args []string) error {
	if len(args) == 0 {
		return cmdChannelList(ctx, nil)
	}
	switch args[0] {
	case "list":
		return cmdChannelList(ctx, args[1:])
	case "show":
		return cmdChannelShow(ctx, args[1:])
	case "post":
		return cmdChannelPost(ctx, args[1:])
	case "settle":
		return cmdChannelClose(ctx, args[1:], domain.CoordinationSettled)
	case "close":
		return cmdChannelClose(ctx, args[1:], domain.CoordinationClosed)
	default:
		return fmt.Errorf("unknown channel command %q (list, show, post, settle, close)", args[0])
	}
}

type channelList struct {
	Channels []domain.CoordinationChannel `json:"channels"`
}

func cmdChannelList(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("channel list", flag.ExitOnError)
	project := fs.String("project", "", "project id or slug")
	task := fs.String("task", "", "only the channels this task is party to")
	all := fs.Bool("all", false, "include closed channels")
	asJSON := fs.Bool("json", false, "machine-readable output")
	fs.Usage = func() {
		fmt.Fprint(os.Stderr, `conductor channel list — overlaps being coordinated right now

Each channel is two or more efforts that met on the same files or the same intent. Nobody
in one is blocked; the channel is where they say what they have already tried.

Flags:
`)
		fs.PrintDefaults()
	}
	if _, err := parseFlags(fs, args); err != nil {
		return err
	}
	api, creds, err := mustClient()
	if err != nil {
		return err
	}
	ref, err := projectRef(*project, creds)
	if err != nil {
		return err
	}
	path := "/v1/projects/" + ref + "/coordination"
	q := url.Values{}
	if *all {
		q.Set("all", "true")
	}
	if *task != "" {
		q.Set("task", *task)
	}
	if len(q) > 0 {
		path += "?" + q.Encode()
	}
	var out channelList
	if err := api.Get(ctx, path, &out); err != nil {
		return err
	}
	if *asJSON {
		return emit(out)
	}
	if len(out.Channels) == 0 {
		fmt.Println("No overlaps being coordinated.")
		return nil
	}
	for _, ch := range out.Channels {
		fmt.Printf("%-6s %-9s %s\n", ch.Ref, ch.State, ch.Topic)
		fmt.Printf("       %s\n", strings.Join(memberRefs(ch), "  "))
	}
	fmt.Printf("\nRead one with: conductor channel show <ref>\n")
	return nil
}

func memberRefs(ch domain.CoordinationChannel) []string {
	out := make([]string, 0, len(ch.Members))
	for _, m := range ch.Members {
		label := m.TaskRef + " (" + m.Handle + ")"
		if m.Role == domain.RoleHolder {
			label += " held first"
		}
		out = append(out, label)
	}
	return out
}

func cmdChannelShow(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("channel show", flag.ExitOnError)
	project := fs.String("project", "", "project id or slug")
	asJSON := fs.Bool("json", false, "machine-readable output")
	fs.Usage = func() {
		fmt.Fprint(os.Stderr, `conductor channel show <ref> — read one coordination channel

  conductor channel show CH-3

Flags:
`)
		fs.PrintDefaults()
	}
	positional, err := parseFlags(fs, args)
	if err != nil {
		return err
	}
	if len(positional) == 0 {
		return errors.New("which channel? e.g. conductor channel show CH-3")
	}
	api, creds, err := mustClient()
	if err != nil {
		return err
	}
	ref, err := projectRef(*project, creds)
	if err != nil {
		return err
	}
	var ch domain.CoordinationChannel
	if err := api.Get(ctx,
		"/v1/projects/"+ref+"/coordination/"+url.PathEscape(positional[0]), &ch); err != nil {
		return err
	}
	if *asJSON {
		return emit(ch)
	}
	fmt.Printf("%s  %s  [%s]\n", ch.Ref, ch.Topic, ch.State)
	for _, m := range memberRefs(ch) {
		fmt.Printf("  %s\n", m)
	}
	if len(ch.Messages) > 0 {
		fmt.Println()
	}
	for _, m := range ch.Messages {
		who := m.Handle
		if m.System {
			who = "conductor"
		}
		fmt.Printf("  %s  %-9s %s\n", m.CreatedAt.Format(time.RFC3339), m.Kind, who)
		fmt.Printf("      %s\n", m.Body)
	}
	if ch.State != domain.CoordinationClosed {
		fmt.Printf("\nAdd to it with: conductor channel post %s --kind finding \"…\"\n", ch.Ref)
	}
	return nil
}

func cmdChannelPost(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("channel post", flag.ExitOnError)
	project := fs.String("project", "", "project id or slug")
	kind := fs.String("kind", "note", "note, finding, direction, division or handoff")
	task := fs.String("task", "", "the task you are posting on behalf of")
	asJSON := fs.Bool("json", false, "machine-readable output")
	fs.Usage = func() {
		fmt.Fprint(os.Stderr, `conductor channel post <ref> "<message>" — say something in a channel

Post a finding the moment you learn something that changes what the other effort should do.
That is the whole point of the channel: the overlap gets spent once instead of twice.

  conductor channel post CH-3 --kind finding "The retry loop is in router.go, not dispatch.go"
  conductor channel post CH-3 --kind direction "I am taking the parser; leaving the cache alone"

Messages are clamped to a summary's length. Never paste a transcript or model output.

Flags:
`)
		fs.PrintDefaults()
	}
	positional, err := parseFlags(fs, args)
	if err != nil {
		return err
	}
	if len(positional) < 2 {
		return errors.New(`usage: conductor channel post <ref> "<message>"`)
	}
	api, creds, err := mustClient()
	if err != nil {
		return err
	}
	ref, err := projectRef(*project, creds)
	if err != nil {
		return err
	}
	var msg domain.CoordinationMessage
	if err := api.Post(ctx,
		"/v1/projects/"+ref+"/coordination/"+url.PathEscape(positional[0])+"/messages",
		map[string]any{
			"kind": *kind, "body": strings.Join(positional[1:], " "), "task_id": *task,
		}, &msg); err != nil {
		return err
	}
	if *asJSON {
		return emit(msg)
	}
	fmt.Printf("Posted to %s.\n", positional[0])
	return nil
}

func cmdChannelClose(ctx context.Context, args []string, state domain.CoordinationState) error {
	name := "channel " + string(state)
	fs := flag.NewFlagSet(name, flag.ExitOnError)
	project := fs.String("project", "", "project id or slug")
	note := fs.String("note", "", "what was agreed")
	asJSON := fs.Bool("json", false, "machine-readable output")
	fs.Usage = func() {
		fmt.Fprintf(os.Stderr, `conductor %s <ref> — %s

settle records that the members agreed how to divide the work; the channel stays readable.
close says the overlap is over. Conductor closes a channel by itself once fewer than two of
its member tasks are still in flight, so closing by hand is rarely needed.

Flags:
`, name, map[domain.CoordinationState]string{
			domain.CoordinationSettled: "mark an overlap as agreed",
			domain.CoordinationClosed:  "mark an overlap as over",
		}[state])
		fs.PrintDefaults()
	}
	positional, err := parseFlags(fs, args)
	if err != nil {
		return err
	}
	if len(positional) == 0 {
		return fmt.Errorf("which channel? e.g. conductor %s CH-3", name)
	}
	api, creds, err := mustClient()
	if err != nil {
		return err
	}
	ref, err := projectRef(*project, creds)
	if err != nil {
		return err
	}
	var ch domain.CoordinationChannel
	if err := api.Post(ctx,
		"/v1/projects/"+ref+"/coordination/"+url.PathEscape(positional[0])+"/close",
		map[string]any{"state": string(state), "note": *note}, &ch); err != nil {
		return err
	}
	if *asJSON {
		return emit(ch)
	}
	fmt.Printf("%s is %s.\n", ch.Ref, ch.State)
	return nil
}
