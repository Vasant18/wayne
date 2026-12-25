// Command wayne runs one agent task against a directory.
//
//	wayne -dir ~/code/project "explain how requests are routed"
//	wayne -write "add a README section on configuration"
//	wayne -journal run.wal -write "rename the config package"
//	wayne -resume run.wal -write
//	wayne -mcp servers.json "triage the open issues"
//
// The agent can list, read and search files under -dir. With -write it can
// also write files there, after you approve each write. With -mcp it also
// gets the tools of the MCP servers in that file; each call to them asks
// first, unless the server is marked trusted and the tool is read-only.
package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"time"

	"github.com/anthropics/anthropic-sdk-go/option"

	"github.com/Vasant18/wayne"
	"github.com/Vasant18/wayne/internal/providers"
	"github.com/Vasant18/wayne/internal/version"
	"github.com/Vasant18/wayne/journal"
	"github.com/Vasant18/wayne/llm"
	"github.com/Vasant18/wayne/llm/anthropic"
	"github.com/Vasant18/wayne/tool"
	"github.com/Vasant18/wayne/tools/files"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	os.Exit(run(ctx, os.Args[1:], os.Stdin, os.Stdout, os.Stderr))
}

// sdkOptions lets tests point the CLI at a fake API.
var sdkOptions []option.RequestOption

const systemPrompt = `You are WAYNE, an agent working inside one directory, the workspace.
All paths are relative to the workspace. Look at the files before you answer
questions about them, and say which files your answer is based on.
Be direct and concise.`

func run(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	fl := flag.NewFlagSet("wayne", flag.ContinueOnError)
	fl.SetOutput(stderr)
	dir := fl.String("dir", ".", "workspace directory")
	providerName := fl.String("provider", envOr("WAYNE_PROVIDER", "anthropic"), providers.Names)
	model := fl.String("model", os.Getenv("WAYNE_MODEL"), "model id (default "+anthropic.DefaultModel+" for anthropic)")
	baseURL := fl.String("base-url", "", "API root; for ollama the default is "+providers.OllamaBaseURL)
	effort := fl.String("effort", "", "low, medium, high (and xhigh, max for anthropic)")
	write := fl.Bool("write", false, "let the agent write files (each write asks first)")
	yes := fl.Bool("yes", false, "approve every write without asking")
	maxSteps := fl.Int("max-steps", 25, "model calls before giving up")
	maxTokens := fl.Int("max-tokens", 0, "token budget for the run, 0 for none")
	timeout := fl.Duration("timeout", 10*time.Minute, "wall-clock budget for the run")
	tracePath := fl.String("trace", "", "write a JSONL trace of the run to this file")
	verbose := fl.Bool("v", false, "print tool output too")
	stream := fl.Bool("stream", true, "print the model's text as it is written")
	compactAt := fl.Int("compact-at", 200_000, "summarize and start a fresh context past this many tokens, 0 never")
	journalPath := fl.String("journal", "", "record the run in this file so it can be resumed")
	resumePath := fl.String("resume", "", "resume the run recorded in this file (use the same -dir, -write and -mcp)")
	mcpPath := fl.String("mcp", "", "load tools from the MCP servers in this JSON file")
	showVersion := fl.Bool("version", false, "print the version and exit")
	explore := fl.Bool("explore", false, "give the agent a read-only sub-agent for wide searches of the workspace")
	fl.Usage = func() {
		fmt.Fprintln(stderr, "usage: wayne [flags] task...")
		fmt.Fprintln(stderr, "       wayne -resume run.wal [flags]")
		fl.PrintDefaults()
	}
	if err := fl.Parse(args); err != nil {
		return 2
	}
	if *showVersion {
		fmt.Fprintln(stdout, version.String("wayne"))
		return 0
	}
	task := strings.TrimSpace(strings.Join(fl.Args(), " "))
	if (task == "") == (*resumePath == "") || (*journalPath != "" && *resumePath != "") {
		fl.Usage()
		return 2
	}

	ws, err := files.Open(*dir)
	if err != nil {
		printErr(stderr, err)
		return 1
	}
	defer ws.Close()

	prov, err := providers.New(*providerName, *model, *effort, *baseURL, sdkOptions)
	if err != nil {
		printErr(stderr, err)
		return 2
	}

	tools := ws.ReadTools()
	if *write {
		tools = append(tools, ws.WriteTool())
	}
	if *mcpPath != "" {
		clients, err := connectMCP(ctx, *mcpPath, *verbose, stderr)
		if err != nil {
			printErr(stderr, err)
			return 1
		}
		defer closeMCP(clients)
		for _, c := range clients {
			tools = append(tools, c.Tools()...)
		}
	}
	if *explore {
		explorer, err := exploreAgent(prov.Model, ws, *compactAt)
		if err != nil {
			printErr(stderr, err)
			return 1
		}
		tools = append(tools, explorer)
	}
	reg, err := tool.NewRegistry(tools...)
	if err != nil {
		printErr(stderr, err)
		return 1
	}

	observer := printer(stderr, *verbose)
	if *tracePath != "" {
		f, err := os.Create(*tracePath)
		if err != nil {
			printErr(stderr, err)
			return 1
		}
		defer f.Close()
		observer = wayne.Observers(observer, wayne.JSONL(f))
	}

	var approver wayne.Approver = terminalApprover(bufio.NewReader(stdin), stderr)
	if *yes {
		approver = wayne.AllowAll
	}

	engine, err := wayne.New(wayne.Config{
		Model:     prov.Model,
		Tools:     reg,
		System:    systemPrompt,
		Budget:    wayne.Budget{MaxSteps: *maxSteps, MaxTokens: *maxTokens, MaxDuration: *timeout},
		Stream:    *stream,
		CompactAt: *compactAt,
		Approver:  approver,
		Observer:  observer,
	})
	if err != nil {
		printErr(stderr, err)
		return 1
	}

	fmt.Fprintf(stderr, "WAYNE · %s · %s · %d tools\n", prov.Name, ws.Dir(), reg.Len())
	var res *wayne.Result
	switch {
	case *resumePath != "":
		j, jerr := journal.Open(*resumePath)
		if jerr != nil {
			printErr(stderr, jerr)
			return 1
		}
		defer j.Close()
		res, err = engine.Resume(ctx, j)
	case *journalPath != "":
		j, jerr := journal.Open(*journalPath)
		if jerr != nil {
			printErr(stderr, jerr)
			return 1
		}
		defer j.Close()
		if recs, _ := j.Records(); len(recs) > 0 {
			fmt.Fprintf(stderr, "wayne: %s already holds run %s; continue it with -resume\n", *journalPath, recs[0].RunID)
			return 2
		}
		res, err = engine.Run(ctx, task, wayne.WithJournal(j))
	default:
		res, err = engine.Run(ctx, task)
	}
	if res == nil {
		printErr(stderr, err)
		return 1
	}
	if res.Output != "" {
		fmt.Fprintln(stdout, safeText(strings.TrimSpace(res.Output)))
	}
	if err != nil && res.Status != wayne.StatusCanceled && *journalPath+*resumePath != "" {
		fmt.Fprintf(stderr, "wayne: the run is journaled; continue it with: wayne -resume %s\n", *journalPath+*resumePath)
	}
	if err != nil {
		var le *llm.Error
		if errors.As(err, &le) && le.Kind == llm.ErrAuth {
			fmt.Fprintln(stderr, "wayne: the API rejected the credentials;", prov.KeyHelp)
		}
		printErr(stderr, err)
	}
	switch res.Status {
	case wayne.StatusDone:
		return 0
	case wayne.StatusFailed, wayne.StatusCanceled:
		return 1
	}
	return 3
}

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

// printErr shows an error with control characters escaped: errors can carry
// text from MCP servers and APIs, which must not reach the terminal raw.
func printErr(w io.Writer, err error) {
	fmt.Fprintln(w, "wayne:", safeText(err.Error()))
}
