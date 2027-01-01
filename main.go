package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"strings"
)

const rootUsage = `intern - irvc bridge and ACP runner for coding agents

Usage:
  intern [global flags] <command> [args]

Commands:
  daemon [--acp-cmd CMD] [--model MODEL] [--thought-level LEVEL] [--mode MODE] [--ui-addr ADDR]  connect to irvc, drive Space coordinators & workers, and serve MCP over Unix socket
  mcp [--role coordinator|worker] [--space ID] [--worker ID]                                     run the role-scoped stdio MCP server
  status                                                                                         print daemon status as JSON

Global flags:
  --config PATH       config file path (default: $XDG_CONFIG_HOME/intern/config.json)
  --irvc-url URL      irvc server URL (env: INTERN_IRVC_URL)
  --repos-dir PATH    root folder holding repositories (env: INTERN_REPOS_DIR)
  --socket PATH       daemon Unix socket path (env: INTERN_SOCKET)
  --state-dir PATH    state directory for intern.db, spaces, worktrees, and scratch (env: INTERN_STATE_DIR)

Environment:
  INTERN_IRVC_TOKEN   bot bearer token from "irvc bot create" (required for daemon)
  INTERN_UI_ADDR      optional loopback address for local web UI (e.g. 127.0.0.1:7842)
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

	switch rest[0] {
	case "daemon":
		dfs := flag.NewFlagSet("intern daemon", flag.ContinueOnError)
		acpCmd := dfs.String("acp-cmd", "", "")
		model := dfs.String("model", "", "")
		thoughtLevel := dfs.String("thought-level", "", "")
		mode := dfs.String("mode", "", "")
		uiAddr := dfs.String("ui-addr", "", "")
		if err := dfs.Parse(rest[1:]); err != nil {
			return err
		}
		if v := strings.TrimSpace(*acpCmd); v != "" {
			overrides.ACPCommand = strings.Fields(v)
		}
		overrides.ACPModel = strings.TrimSpace(*model)
		overrides.ACPThoughtLevel = strings.TrimSpace(*thoughtLevel)
		overrides.ACPMode = strings.TrimSpace(*mode)
		overrides.UIAddr = strings.TrimSpace(*uiAddr)
		cfg, err := loadConfig(configPath, overrides)
		if err != nil {
			return err
		}
		return runDaemon(cfg, configPath)
	case "mcp":
		mfs := flag.NewFlagSet("intern mcp", flag.ContinueOnError)
		roleFlag := mfs.String("role", string(MCPRoleCoordinator), "")
		spaceFlag := mfs.String("space", "", "")
		workerFlag := mfs.String("worker", "", "")
		if err := mfs.Parse(rest[1:]); err != nil {
			return err
		}
		role := MCPRole(strings.ToLower(strings.TrimSpace(*roleFlag)))
		if role != MCPRoleCoordinator && role != MCPRoleWorker {
			return fmt.Errorf("invalid --role %q: use \"coordinator\" or \"worker\"", *roleFlag)
		}
		cfg, err := loadConfig(configPath, overrides)
		if err != nil {
			return err
		}
		client := newDaemonClient(cfg.SocketPath).withToken(strings.TrimSpace(os.Getenv("INTERN_MCP_TOKEN")))
		return runMCP(client, MCPConfig{
			Role:            role,
			SpaceID:         strings.TrimSpace(*spaceFlag),
			WorkerID:        strings.TrimSpace(*workerFlag),
			WorkersDisabled: !cfg.workersEnabled(),
			PersonaText:     cfg.PersonaText,
			ReplyMode:       cfg.replyMode(),
		}, os.Stdin, os.Stdout)
	case "status":
		cfg, err := loadConfig(configPath, overrides)
		if err != nil {
			return err
		}
		client := newDaemonClient(cfg.SocketPath)
		st, err := client.Status()
		if err != nil {
			return err
		}
		return printJSON(st)
	default:
		return fmt.Errorf("unknown command %q\n\n%s", rest[0], rootUsage)
	}
}

func printJSON(v any) error {
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}
