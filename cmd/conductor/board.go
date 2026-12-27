package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/aburan28/conductor/internal/client"
	"github.com/aburan28/conductor/internal/domain"
)

// The board (docs/BOARD.md): project channels of short, deliberate posts that sessions and
// people address to each other, read by sequence number so a reader resumes where it stopped.

func cmdBoard(ctx context.Context, args []string) error {
	if len(args) > 0 {
		switch sub, rest := args[0], args[1:]; sub {
		case "post":
			return boardPost(ctx, rest)
		case "channels":
			return boardChannels(ctx, rest)
		case "channel":
			return boardChannel(ctx, rest)
		case "retract":
			return boardRetract(ctx, rest)
		case "ack":
			return boardAck(ctx, rest)
		case "watch":
			return boardWatch(ctx, rest)
		}
	}
	// Anything else is a read: nothing, flags, or a channel name.
	return boardList(ctx, args)
}

// boardTarget is where a board command sends its requests.
type boardTarget struct {
	api  *client.Client
	path string // /v1/projects/{project}/board
}

func newBoardTarget(api *client.Client, project string) boardTarget {
	return boardTarget{api: api, path: "/v1/projects/" + url.PathEscape(project) + "/board"}
}

func boardConnect(project string) (boardTarget, error) {
	api, creds, err := mustClient()
	if err != nil {
		return boardTarget{}, err
	}
	ref, err := projectRef(project, creds)
	if err != nil {
		return boardTarget{}, err
	}
	return newBoardTarget(api, ref), nil
}

// boardQuery is what a read of the board asks for.
type boardQuery struct {
	Channel, Task, Thread, Mention, Author, Kinds string
	Since                                         int64
	Limit                                         int
	Ack                                           bool
}

func (q boardQuery) query() string {
	since, limit, ack := "", "", ""
	if q.Since > 0 {
		since = strconv.FormatInt(q.Since, 10)
	}
	if q.Limit > 0 {
		limit = strconv.Itoa(q.Limit)
	}
	if q.Ack {
		ack = "1"
	}
	return client.Query("channel", q.Channel, "task", q.Task, "thread", q.Thread,
		"mention", strings.TrimPrefix(q.Mention, "@"), "author", strings.TrimPrefix(q.Author, "@"),
		"kind", q.Kinds, "since", since, "limit", limit, "ack", ack)
}

// next is the command that reads on from seq with the same filters.
func (q boardQuery) next(seq int64) string {
	words := []string{"conductor", "board"}
	if q.Channel != "" {
		words = append(words, q.Channel)
	}
	for _, f := range [][2]string{{"--task", q.Task}, {"--thread", q.Thread}, {"--mention", q.Mention},
		{"--author", q.Author}, {"--kind", q.Kinds}} {
		if f[1] != "" {
			words = append(words, f[0], f[1])
		}
	}
	return strings.Join(append(words, "--since", strconv.FormatInt(seq, 10)), " ")
}

type boardPage struct {
	Posts     []domain.BoardPost `json:"posts"`
	NextSince int64              `json:"next_since"`
	Latest    int64              `json:"latest"`
	Cursor    int64              `json:"cursor"`
}

func (t boardTarget) read(ctx context.Context, q boardQuery) (boardPage, error) {
	var page boardPage
	err := t.api.Get(ctx, t.path+"/posts"+q.query(), &page)
	return page, err
}

// boardFilterFlags declares the flags that `board` and `board watch` share.
func boardFilterFlags(fs *flag.FlagSet, q *boardQuery) {
	fs.Int64Var(&q.Since, "since", 0, "only posts after this sequence number")
	fs.IntVar(&q.Limit, "limit", 0, "at most this many per page (default 100)")
	fs.StringVar(&q.Task, "task", "", "only posts about this task (T-42)")
	fs.StringVar(&q.Kinds, "kind", "", "comma-separated kinds: note,status,question,answer,decision,blocker,handoff")
	fs.StringVar(&q.Mention, "mention", "", "only posts that mention this handle, or me")
	fs.StringVar(&q.Author, "author", "", "only posts by this handle, or me")
	fs.StringVar(&q.Thread, "thread", "", "only this thread (the first post's id)")
}

// boardChannelArg reads the optional channel positional.
func boardChannelArg(positional []string, usage string) (string, error) {
	switch len(positional) {
	case 0:
		return "", nil
	case 1:
		return strings.TrimPrefix(positional[0], "#"), nil
	}
	return "", errors.New("usage: " + usage)
}

func boardList(ctx context.Context, args []string) error {
	var q boardQuery
	fs := flag.NewFlagSet("board", flag.ExitOnError)
	project := fs.String("project", "", "project id or slug")
	asJSON := fs.Bool("json", false, "machine-readable output")
	boardFilterFlags(fs, &q)
	fs.BoolVar(&q.Ack, "ack", false, "mark the channel read up to what is shown (needs a channel)")
	positional, err := parseFlags(fs, args)
	if err != nil {
		return err
	}
	if q.Channel, err = boardChannelArg(positional, "conductor board [channel] [flags]"); err != nil {
		return err
	}
	if q.Ack && q.Channel == "" {
		return errors.New("--ack needs a channel: conductor board <channel> --ack")
	}
	t, err := boardConnect(*project)
	if err != nil {
		return err
	}
	return runBoardList(ctx, t, q, *asJSON, os.Stdout)
}

func runBoardList(ctx context.Context, t boardTarget, q boardQuery, asJSON bool, w io.Writer) error {
	page, err := t.read(ctx, q)
	if err != nil {
		return err
	}
	if asJSON {
		if page.Posts == nil {
			page.Posts = []domain.BoardPost{}
		}
		return emitTo(w, page)
	}
	if len(page.Posts) == 0 {
		fmt.Fprintln(w, "No posts.")
	}
	for _, p := range page.Posts {
		printBoardPost(w, p)
	}
	// Latest counts the whole project, so an empty page has nothing further to offer.
	if len(page.Posts) > 0 && page.Latest > page.NextSince {
		fmt.Fprintf(w, "next: %s\n", q.next(page.NextSince))
	}
	return nil
}

// printBoardPost writes one post: a header line, then the body indented. The id ends the
// header because --reply-to, --thread and retract take it.
func printBoardPost(w io.Writer, p domain.BoardPost) {
	mark, indent := "", "    "
	if p.ThreadID != "" {
		mark, indent = "↳ ", "      "
	}
	head := []string{"#" + p.Channel, strconv.FormatInt(p.Seq, 10),
		"@" + firstNonEmpty(p.Handle, shortID(string(p.Author))), string(p.Kind)}
	if p.TaskRef != "" {
		head = append(head, p.TaskRef)
	}
	head = append(head, humanAgeAt(p.CreatedAt), string(p.ID))
	fmt.Fprintf(w, "%s%s\n", mark, strings.Join(head, "  "))
	body := printable(p.Body)
	if p.DeletedAt != nil {
		body = "(retracted)"
	}
	for _, line := range strings.Split(body, "\n") {
		fmt.Fprintf(w, "%s%s\n", indent, line)
	}
}

// printable drops control characters: a body is another principal's input, and must not be
// able to move the cursor or restyle the reader's terminal.
func printable(s string) string {
	return strings.Map(func(r rune) rune {
		if r != '\n' && r != '\t' && unicode.IsControl(r) {
			return -1
		}
		return r
	}, s)
}

// boardDraft is the body of POST board/posts.
type boardDraft struct {
	Channel   string `json:"channel,omitempty"`
	Body      string `json:"body"`
	Kind      string `json:"kind,omitempty"`
	Task      string `json:"task,omitempty"`
	ThreadID  string `json:"thread_id,omitempty"`
	ClientKey string `json:"client_key,omitempty"`
}

func boardPost(ctx context.Context, args []string) error {
	var d boardDraft
	fs := flag.NewFlagSet("board post", flag.ExitOnError)
	project := fs.String("project", "", "project id or slug")
	asJSON := fs.Bool("json", false, "machine-readable output")
	fs.StringVar(&d.Channel, "channel", "general", "channel to post in (a reply goes to its thread's)")
	fs.StringVar(&d.Kind, "kind", "note", "note, status, question, answer, decision, blocker, or handoff")
	fs.StringVar(&d.Task, "task", "", "the task the post is about (T-42)")
	fs.StringVar(&d.ThreadID, "reply-to", "", "reply in the thread of this post id")
	fs.StringVar(&d.ClientKey, "key", "", "a retry with the same key does not post twice")
	positional, err := parseFlags(fs, args)
	if err != nil {
		return err
	}
	d.Body = strings.Join(positional, " ")
	if d.Body == "-" {
		raw, err := io.ReadAll(os.Stdin)
		if err != nil {
			return fmt.Errorf("reading the post from stdin: %w", err)
		}
		d.Body = string(raw)
	}
	if d.Body = strings.TrimSpace(d.Body); d.Body == "" {
		return errors.New(`usage: conductor board post <body...>  ("-" reads the body from stdin)`)
	}
	d.Channel = strings.TrimPrefix(d.Channel, "#")
	if d.ThreadID != "" {
		d.Channel = ""
	}
	t, err := boardConnect(*project)
	if err != nil {
		return err
	}
	return runBoardPost(ctx, t, d, *asJSON, os.Stdout)
}

func runBoardPost(ctx context.Context, t boardTarget, d boardDraft, asJSON bool, w io.Writer) error {
	var p domain.BoardPost
	if err := t.api.Post(ctx, t.path+"/posts", d, &p); err != nil {
		return err
	}
	if asJSON {
		return emitTo(w, p)
	}
	fmt.Fprintf(w, "posted #%s %d %s\n", p.Channel, p.Seq, p.ID)
	return nil
}

func boardChannels(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("board channels", flag.ExitOnError)
	project := fs.String("project", "", "project id or slug")
	asJSON := fs.Bool("json", false, "machine-readable output")
	archived := fs.Bool("archived", false, "include archived channels")
	positional, err := parseFlags(fs, args)
	if err != nil {
		return err
	}
	if len(positional) != 0 {
		return errors.New("usage: conductor board channels [--archived]")
	}
	t, err := boardConnect(*project)
	if err != nil {
		return err
	}
	return runBoardChannels(ctx, t, *archived, *asJSON, os.Stdout)
}

func runBoardChannels(ctx context.Context, t boardTarget, archived, asJSON bool, w io.Writer) error {
	var out struct {
		Channels []domain.BoardChannel `json:"channels"`
	}
	q := ""
	if archived {
		q = client.Query("archived", "1")
	}
	if err := t.api.Get(ctx, t.path+"/channels"+q, &out); err != nil {
		return err
	}
	if asJSON {
		if out.Channels == nil {
			out.Channels = []domain.BoardChannel{}
		}
		return emitTo(w, out.Channels)
	}
	if len(out.Channels) == 0 {
		fmt.Fprintln(w, "No channels yet. The first `conductor board post` opens #general.")
		return nil
	}
	fmt.Fprintf(w, "%-20s %6s %8s %8s  %s\n", "NAME", "UNREAD", "LAST_SEQ", "CURSOR", "TOPIC")
	for _, c := range out.Channels {
		topic := printable(c.Topic)
		if c.ArchivedAt != nil {
			topic = strings.TrimSpace("(archived) " + topic)
		}
		fmt.Fprintf(w, "%-20s %6d %8d %8d  %s\n", c.Name, c.Unread, c.LastSeq, c.Cursor, topic)
	}
	return nil
}

const boardChannelUsage = "usage: conductor board channel create <name> [--topic T] | archive <name>"

func boardChannel(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("board channel", flag.ExitOnError)
	project := fs.String("project", "", "project id or slug")
	asJSON := fs.Bool("json", false, "machine-readable output")
	topic := fs.String("topic", "", "what the channel is for (create)")
	positional, err := parseFlags(fs, args)
	if err != nil {
		return err
	}
	if len(positional) != 2 || (positional[0] != "create" && positional[0] != "archive") {
		return errors.New(boardChannelUsage)
	}
	verb, name := positional[0], strings.TrimPrefix(positional[1], "#")
	if verb == "archive" && *topic != "" {
		return errors.New("--topic only applies to `board channel create`")
	}
	t, err := boardConnect(*project)
	if err != nil {
		return err
	}
	if verb == "create" {
		return runBoardChannelCreate(ctx, t, name, *topic, *asJSON, os.Stdout)
	}
	return runBoardChannelArchive(ctx, t, name, *asJSON, os.Stdout)
}

func runBoardChannelCreate(ctx context.Context, t boardTarget, name, topic string, asJSON bool, w io.Writer) error {
	var c domain.BoardChannel
	if err := t.api.Post(ctx, t.path+"/channels", map[string]string{"name": name, "topic": topic}, &c); err != nil {
		return err
	}
	if asJSON {
		return emitTo(w, c)
	}
	fmt.Fprintf(w, "Created #%s.\n", c.Name)
	return nil
}

func runBoardChannelArchive(ctx context.Context, t boardTarget, name string, asJSON bool, w io.Writer) error {
	var out struct {
		Archived bool `json:"archived"`
	}
	if err := t.api.Post(ctx, t.path+"/channels/"+url.PathEscape(name)+"/archive", struct{}{}, &out); err != nil {
		return err
	}
	if asJSON {
		return emitTo(w, out)
	}
	fmt.Fprintf(w, "Archived #%s.\n", name)
	return nil
}

func boardRetract(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("board retract", flag.ExitOnError)
	project := fs.String("project", "", "project id or slug")
	asJSON := fs.Bool("json", false, "machine-readable output")
	positional, err := parseFlags(fs, args)
	if err != nil {
		return err
	}
	if len(positional) != 1 {
		return errors.New("usage: conductor board retract <post-id>")
	}
	t, err := boardConnect(*project)
	if err != nil {
		return err
	}
	return runBoardRetract(ctx, t, positional[0], *asJSON, os.Stdout)
}

func runBoardRetract(ctx context.Context, t boardTarget, id string, asJSON bool, w io.Writer) error {
	var out struct {
		Retracted bool `json:"retracted"`
	}
	if err := t.api.Delete(ctx, t.path+"/posts/"+url.PathEscape(id), &out); err != nil {
		return err
	}
	if asJSON {
		return emitTo(w, out)
	}
	fmt.Fprintf(w, "Retracted %s.\n", id)
	return nil
}

func boardAck(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("board ack", flag.ExitOnError)
	project := fs.String("project", "", "project id or slug")
	asJSON := fs.Bool("json", false, "machine-readable output")
	positional, err := parseFlags(fs, args)
	if err != nil {
		return err
	}
	const usage = "usage: conductor board ack <channel> <seq>"
	if len(positional) != 2 {
		return errors.New(usage)
	}
	seq, err := strconv.ParseInt(positional[1], 10, 64)
	if err != nil || seq < 0 {
		return errors.New(usage)
	}
	t, err := boardConnect(*project)
	if err != nil {
		return err
	}
	return runBoardAck(ctx, t, strings.TrimPrefix(positional[0], "#"), seq, *asJSON, os.Stdout)
}

func runBoardAck(ctx context.Context, t boardTarget, channel string, seq int64, asJSON bool, w io.Writer) error {
	var out struct {
		Cursor int64 `json:"cursor"`
	}
	if err := t.api.Post(ctx, t.path+"/ack", map[string]any{"channel": channel, "seq": seq}, &out); err != nil {
		return err
	}
	if asJSON {
		return emitTo(w, out)
	}
	fmt.Fprintf(w, "#%s read up to %d.\n", channel, out.Cursor)
	return nil
}

func boardWatch(ctx context.Context, args []string) error {
	var q boardQuery
	fs := flag.NewFlagSet("board watch", flag.ExitOnError)
	project := fs.String("project", "", "project id or slug")
	asJSON := fs.Bool("json", false, "one JSON object per post")
	interval := fs.Duration("interval", 3*time.Second, "how often to look for new posts")
	boardFilterFlags(fs, &q)
	positional, err := parseFlags(fs, args)
	if err != nil {
		return err
	}
	if q.Channel, err = boardChannelArg(positional, "conductor board watch [channel] [--interval 3s]"); err != nil {
		return err
	}
	if *interval <= 0 {
		return errors.New("--interval must be positive")
	}
	// --since 0 asks for the whole history; no --since asks only for what arrives from now.
	fromNow := true
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "since" {
			fromNow = false
		}
	})
	t, err := boardConnect(*project)
	if err != nil {
		return err
	}
	return runBoardWatch(ctx, t, q, fromNow, *interval, *asJSON, os.Stdout)
}

// runBoardWatch prints posts as they arrive until ctx ends, which is not an error.
func runBoardWatch(ctx context.Context, t boardTarget, q boardQuery, fromNow bool, interval time.Duration, asJSON bool, w io.Writer) error {
	if fromNow {
		probe := q
		probe.Limit = 1
		page, err := t.read(ctx, probe)
		if ctx.Err() != nil {
			return nil
		}
		if err != nil {
			return err
		}
		q.Since = page.Latest
	}
	for {
		page, err := t.read(ctx, q)
		if ctx.Err() != nil {
			return nil
		}
		if err != nil {
			// A restart or a dropped connection should not end a long watch.
			var apiErr *client.APIError
			if errors.As(err, &apiErr) && !apiErr.Transient() {
				return err
			}
			fmt.Fprintln(os.Stderr, "board watch:", err, "(retrying)")
		}
		for _, p := range page.Posts {
			if asJSON {
				if err := emitTo(w, p); err != nil {
					return err
				}
				continue
			}
			printBoardPost(w, p)
		}
		if page.NextSince > q.Since {
			q.Since = page.NextSince
			// More is already waiting.
			if page.Latest > page.NextSince {
				continue
			}
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(interval):
		}
	}
}
