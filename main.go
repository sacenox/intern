package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"strconv"
	"strings"
)

const rootUsage = `intern - headless chat bridge and MCP sidecar for coding agents

Usage:
  intern [global flags] <command> [args]

Commands:
  login [--stdin] [--no-verify]                         verify and save irvc bot token to a 0600 file
  logout                                                remove the saved irvc bot token file
  acp [--channel <id|name>] [--cwd DIR] [--model ID] [--mode MODE] [--cmd CMD] [--session ID] [--new-session] [--no-sandbox] [--no-context] [--timeout SEC]
                                                        run daemon in-process (if not running), drive agy over ACP, and route approvals to irvc
  daemon                                                connect to irvc and serve local Unix socket only
  watch [--once] [--channel <id|name>] [--no-context]   stream incoming chat events and unread channel context
  mcp                                                   run the stdio MCP server
  status                                                print daemon status as JSON
  active                                                print active chat event and resolved co-author as JSON
  channels                                              list channels and DMs
  catchup <channel_id> [--since ID] [--limit N] [--peek] [--json]
                                                        print unread messages and thread replies since last seen
  history <channel_id> [--limit N] [--before ID] [--since ID]
                                                        print recent messages in a channel or DM
  thread <message_id>                                   print a thread root and its replies
  reply <channel_id> [--reply-to ID] [--thread ID] ...  send a message and mark the channel read
  react <message_id> <emoji>                            toggle a reaction on a message (Unicode emoji or :name:)
  upload <channel_id> [--reply-to ID] [--thread ID] <file> [caption...]
                                                        upload media and post it in a channel or DM
  read <channel_id>                                     mark a channel or DM as read
  typing <channel_id>                                   send a typing indicator
  approve [--channel TARGET] [--timeout SEC] [--cwd DIR] [--reason TEXT] [--tool NAME] <command...>
                                                        request approval in chat (exit 0=ok, 2=deny, 3=timeout)
  commit [--repo DIR] [--co-author "Name <email>"] [--no-co-author] [git commit args...]
                                                        run git commit with deterministic Co-Authored-By trailer
  pr [--repo-dir DIR] [--body TEXT | --body-file PATH] [gh pr create args...]
                                                        run gh pr create with deterministic chat context footer
  hook pre-tool [--all] [--timeout SEC] [--channel TARGET] [--allow-decision allow|auto_approve]
                                                        handle a PreToolUse lifecycle hook on stdin/stdout
  hook post-tool                                        handle a PostToolUse lifecycle hook on stdin/stdout
  hook stop                                             handle a Stop lifecycle hook on stdin/stdout
  ui [--listen ADDR]                                    serve the local observability and trace review UI

Global flags:
  --config PATH       config file path (default: $XDG_CONFIG_HOME/intern/config.json)
  --irvc-url URL      irvc server URL (env: INTERN_IRVC_URL)
  --repos-dir PATH    root folder holding repositories (env: INTERN_REPOS_DIR)
  --socket PATH       daemon Unix socket path (env: INTERN_SOCKET)
  --state-dir PATH    state directory for queue and cursor (env: INTERN_STATE_DIR)
  --token-file PATH   token file path (default: $XDG_CONFIG_HOME/intern/token, env: INTERN_TOKEN_FILE)

Environment:
  INTERN_IRVC_TOKEN   optional bot bearer token override (otherwise read from token file)
`

type exitError struct {
	code int
	msg  string
}

func (e exitError) Error() string { return e.msg }

func main() {
	if err := runCLI(os.Args[1:]); err != nil {
		if err.Error() != "" {
			fmt.Fprintln(os.Stderr, err)
		}
		var ee exitError
		if errors.As(err, &ee) {
			os.Exit(ee.code)
		}
		os.Exit(1)
	}
}

func runCLI(args []string) error {
	var configPath string
	var overrides Config
	fs := flag.NewFlagSet("intern", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	fs.Usage = func() { fmt.Fprint(os.Stderr, rootUsage) }
	fs.StringVar(&configPath, "config", "", "")
	fs.StringVar(&overrides.IrvcURL, "irvc-url", "", "")
	fs.StringVar(&overrides.ReposDir, "repos-dir", "", "")
	fs.StringVar(&overrides.SocketPath, "socket", "", "")
	fs.StringVar(&overrides.StateDir, "state-dir", "", "")
	fs.StringVar(&overrides.TokenFile, "token-file", "", "")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	rest := fs.Args()
	if len(rest) == 0 {
		fmt.Fprint(os.Stderr, rootUsage)
		return nil
	}

	cfg, err := loadConfig(configPath, overrides)
	if err != nil {
		return err
	}
	client := newDaemonClient(cfg.SocketPath)

	switch rest[0] {
	case "login":
		lfs := flag.NewFlagSet("intern login", flag.ContinueOnError)
		fromStdin := lfs.Bool("stdin", false, "")
		noVerify := lfs.Bool("no-verify", false, "")
		if err := lfs.Parse(rest[1:]); err != nil {
			return err
		}
		return runLogin(cfg, *fromStdin, *noVerify)
	case "logout":
		return runLogout(cfg)
	case "daemon":
		return runDaemon(cfg)
	case "acp":
		afs := flag.NewFlagSet("intern acp", flag.ContinueOnError)
		defaultMode := strings.TrimSpace(cfg.ACPMode)
		if defaultMode == "" {
			defaultMode = "auto"
		}
		opts := acpOptions{
			ConfigPath: configPath,
			Model:      cfg.ACPModel,
			Mode:       defaultMode,
			TimeoutSec: cfg.ApprovalTimeoutSec,
		}
		var cmdStr string
		var noSandbox bool
		afs.StringVar(&opts.Channel, "channel", "", "")
		afs.StringVar(&opts.Cwd, "cwd", "", "")
		afs.StringVar(&opts.Model, "model", cfg.ACPModel, "")
		afs.StringVar(&opts.Mode, "mode", defaultMode, "")
		afs.StringVar(&cmdStr, "cmd", "", "")
		afs.StringVar(&opts.SessionID, "session", "", "")
		afs.BoolVar(&opts.NewSession, "new-session", false, "")
		afs.BoolVar(&noSandbox, "no-sandbox", false, "")
		afs.BoolVar(&opts.NoContext, "no-context", false, "")
		afs.IntVar(&opts.TimeoutSec, "timeout", cfg.ApprovalTimeoutSec, "")
		if err := afs.Parse(rest[1:]); err != nil {
			return err
		}
		if strings.TrimSpace(cmdStr) != "" {
			opts.Command = strings.Fields(cmdStr)
		} else if len(cfg.ACPCommand) > 0 {
			opts.Command = append([]string(nil), cfg.ACPCommand...)
		} else if noSandbox {
			opts.Command = []string{"agy", "acp"}
		} else {
			opts.Command = []string{"agy", "acp", "--sandbox"}
		}
		return runACP(cfg, client, opts)
	case "watch":
		wfs := flag.NewFlagSet("intern watch", flag.ContinueOnError)
		once := wfs.Bool("once", false, "")
		channel := wfs.String("channel", "", "")
		noContext := wfs.Bool("no-context", false, "")
		if err := wfs.Parse(rest[1:]); err != nil {
			return err
		}
		return client.Watch(*once, *channel, *noContext, os.Stdout)
	case "mcp":
		return runMCP(client, os.Stdin, os.Stdout)
	case "status":
		st, err := client.Status()
		if err != nil {
			return err
		}
		return printJSON(st)
	case "active":
		ctx, err := client.Active()
		if err != nil {
			return err
		}
		return printJSON(ctx)
	case "channels":
		chs, err := client.Channels()
		if err != nil {
			return err
		}
		for _, ch := range chs {
			fmt.Printf("%d\t%s\t%s\tscope=%s\tunread=%d\n", ch.ID, ch.Type, ch.Name, cfg.channelScope(ch), ch.Unread)
		}
		return nil
	case "catchup":
		if len(rest) < 2 {
			return errors.New("usage: intern catchup <channel_id> [--since ID] [--limit N] [--peek] [--json]")
		}
		chID, err := parseID(rest[1], "channel_id")
		if err != nil {
			return err
		}
		cfs := flag.NewFlagSet("intern catchup", flag.ContinueOnError)
		since := cfs.Int64("since", -1, "")
		limit := cfs.Int("limit", 0, "")
		peek := cfs.Bool("peek", false, "")
		asJSON := cfs.Bool("json", false, "")
		if err := cfs.Parse(rest[2:]); err != nil {
			return err
		}
		hasSince := *since >= 0
		sinceVal := int64(0)
		if hasSince {
			sinceVal = *since
		}
		res, err := client.Catchup(chID, sinceVal, hasSince, *limit, *peek)
		if err != nil {
			return err
		}
		if *asJSON {
			return printJSON(res)
		}
		for _, line := range formatCatchupLines(res) {
			fmt.Println(line)
		}
		if res.Truncated && len(res.Messages) > 0 {
			fmt.Printf("... more unread messages exist; run: intern history %d --before %d --since %d\n",
				res.ChannelID, res.Messages[0].ID, res.SinceID)
		}
		return nil
	case "history":
		if len(rest) < 2 {
			return errors.New("usage: intern history <channel_id> [--limit N] [--before ID] [--since ID]")
		}
		chID, err := parseID(rest[1], "channel_id")
		if err != nil {
			return err
		}
		hfs := flag.NewFlagSet("intern history", flag.ContinueOnError)
		limit := hfs.Int("limit", 0, "")
		before := hfs.Int64("before", 0, "")
		since := hfs.Int64("since", 0, "")
		if err := hfs.Parse(rest[2:]); err != nil {
			return err
		}
		msgs, _, err := client.History(chID, *limit, *before, *since)
		if err != nil {
			return err
		}
		for _, m := range msgs {
			printMessageLine(m)
		}
		return nil
	case "thread":
		if len(rest) != 2 {
			return errors.New("usage: intern thread <message_id>")
		}
		msgID, err := parseID(rest[1], "message_id")
		if err != nil {
			return err
		}
		root, replies, err := client.Thread(msgID)
		if err != nil {
			return err
		}
		printMessageLine(root)
		for _, m := range replies {
			printMessageLine(m)
		}
		return nil
	case "reply":
		if len(rest) < 3 {
			return errors.New("usage: intern reply <channel_id> [--reply-to ID] [--thread ID] <message...>")
		}
		chID, err := parseID(rest[1], "channel_id")
		if err != nil {
			return err
		}
		rfs := flag.NewFlagSet("intern reply", flag.ContinueOnError)
		replyTo := rfs.Int64("reply-to", 0, "")
		threadRoot := rfs.Int64("thread", 0, "")
		if err := rfs.Parse(rest[2:]); err != nil {
			return err
		}
		body := strings.Join(rfs.Args(), " ")
		if strings.TrimSpace(body) == "" {
			return errors.New("usage: intern reply <channel_id> [--reply-to ID] [--thread ID] <message...>")
		}
		msg, err := client.Reply(chID, body, *replyTo, *threadRoot)
		if err != nil {
			return err
		}
		fmt.Printf("sent msg=%d channel=%d\n", msg.ID, msg.ChannelID)
		return nil
	case "react":
		if len(rest) != 3 {
			return errors.New("usage: intern react <message_id> <emoji>")
		}
		msgID, err := parseID(rest[1], "message_id")
		if err != nil {
			return err
		}
		if _, err := client.React(msgID, rest[2]); err != nil {
			return err
		}
		fmt.Printf("reacted %s on msg=%d\n", rest[2], msgID)
		return nil
	case "upload":
		if len(rest) < 3 {
			return errors.New("usage: intern upload <channel_id> [--reply-to ID] [--thread ID] <file> [caption...]")
		}
		chID, err := parseID(rest[1], "channel_id")
		if err != nil {
			return err
		}
		ufs := flag.NewFlagSet("intern upload", flag.ContinueOnError)
		replyTo := ufs.Int64("reply-to", 0, "")
		threadRoot := ufs.Int64("thread", 0, "")
		if err := ufs.Parse(rest[2:]); err != nil {
			return err
		}
		uArgs := ufs.Args()
		if len(uArgs) < 1 {
			return errors.New("usage: intern upload <channel_id> [--reply-to ID] [--thread ID] <file> [caption...]")
		}
		caption := ""
		if len(uArgs) > 1 {
			caption = strings.Join(uArgs[1:], " ")
		}
		u, msg, err := client.Upload(chID, uArgs[0], caption, *replyTo, *threadRoot)
		if err != nil {
			return err
		}
		fmt.Printf("uploaded %s msg=%d channel=%d\n", u, msg.ID, msg.ChannelID)
		return nil
	case "read":
		if len(rest) != 2 {
			return errors.New("usage: intern read <channel_id>")
		}
		chID, err := parseID(rest[1], "channel_id")
		if err != nil {
			return err
		}
		return client.MarkRead(chID)
	case "typing":
		if len(rest) != 2 {
			return errors.New("usage: intern typing <channel_id>")
		}
		chID, err := parseID(rest[1], "channel_id")
		if err != nil {
			return err
		}
		return client.Typing(chID)
	case "approve":
		afs := flag.NewFlagSet("intern approve", flag.ContinueOnError)
		channel := afs.String("channel", "", "")
		timeoutSec := afs.Int("timeout", 0, "")
		cwd := afs.String("cwd", "", "")
		reason := afs.String("reason", "", "")
		tool := afs.String("tool", "run_command", "")
		if err := afs.Parse(rest[1:]); err != nil {
			return err
		}
		cmd := strings.Join(afs.Args(), " ")
		if strings.TrimSpace(cmd) == "" {
			return errors.New("usage: intern approve [--channel TARGET] [--timeout SEC] [--cwd DIR] [--reason TEXT] [--tool NAME] <command...>")
		}
		res, err := client.Approve(ApprovalRequest{
			Command:    cmd,
			Tool:       *tool,
			Reason:     *reason,
			Cwd:        *cwd,
			Channel:    *channel,
			TimeoutSec: *timeoutSec,
		})
		if err != nil {
			return err
		}
		if err := printJSON(res); err != nil {
			return err
		}
		switch res.Status {
		case "approved":
			return nil
		case "denied":
			return exitError{code: 2}
		default:
			return exitError{code: 3}
		}
	case "commit":
		return runCommitCommand(client, cfg, rest[1:])
	case "pr":
		return runPRCommand(client, rest[1:])
	case "hook":
		if len(rest) < 2 {
			return errors.New("usage: intern hook <pre-tool|post-tool|stop> [flags]")
		}
		switch rest[1] {
		case "pre-tool":
			hfs := flag.NewFlagSet("intern hook pre-tool", flag.ContinueOnError)
			opts := preToolHookOpts{
				Allow:           cfg.ApprovalAllow,
				Ask:             cfg.ApprovalAsk,
				EnforceGitTools: cfg.EnforceGitTools,
			}
			hfs.BoolVar(&opts.All, "all", false, "")
			hfs.IntVar(&opts.TimeoutSec, "timeout", 0, "")
			hfs.StringVar(&opts.Channel, "channel", "", "")
			hfs.StringVar(&opts.AllowDecision, "allow-decision", "allow", "")
			if err := hfs.Parse(rest[2:]); err != nil {
				return err
			}
			return runPreToolHook(client, opts, os.Stdin, os.Stdout)
		case "post-tool":
			return runPostToolHook(client, os.Stdin, os.Stdout)
		case "stop":
			return runStopHook(client, os.Stdin, os.Stdout)
		default:
			return fmt.Errorf("unknown hook %q: expected pre-tool, post-tool, or stop", rest[1])
		}
	case "ui":
		ufs := flag.NewFlagSet("intern ui", flag.ContinueOnError)
		defaultListen := cfg.UIListen
		if defaultListen == "" {
			defaultListen = "127.0.0.1:7337"
		}
		listenAddr := ufs.String("listen", defaultListen, "")
		if err := ufs.Parse(rest[1:]); err != nil {
			return err
		}
		return runUI(cfg, client, *listenAddr)
	default:
		return fmt.Errorf("unknown command %q: run intern --help", rest[0])
	}
}

func printMessageLine(m IrvcMessage) {
	fmt.Println(formatMessageLine(m))
}

func parseID(raw, name string) (int64, error) {
	id, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || id <= 0 {
		return 0, fmt.Errorf("%s must be a positive integer, got %q", name, raw)
	}
	return id, nil
}

func printJSON(v any) error {
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}
