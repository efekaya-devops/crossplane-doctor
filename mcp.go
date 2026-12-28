package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

// The MCP server runs the commands of this program as subprocesses, so an
// assistant gets the same answers as a person. No tool changes anything:
// nothing here passes --apply, --fix or a --write flag.

// mcpMaxText keeps one answer within what assistants accept (about 20k tokens).
const mcpMaxText = 60_000

type mcpServer struct {
	dir     string // paths outside it are refused
	context string // kubeconfig context, chosen by the person and not by the assistant

	mu      sync.Mutex // guards out and running
	out     io.Writer
	running map[string]context.CancelFunc
}

type toolArgs map[string]any

func (a toolArgs) str(key string) string {
	s, _ := a[key].(string)
	return strings.TrimSpace(s)
}

// flag returns --name=value, or nothing without a value. The = keeps a value
// that starts with a dash from being read as another flag.
func (a toolArgs) flag(key, name string) []string {
	if v := a.str(key); v != "" {
		return []string{"--" + name + "=" + v}
	}
	return nil
}

type mcpTool struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"inputSchema"`
	Annotations map[string]any `json:"annotations"`

	// command returns the arguments of the command to run, and its stdin.
	command func(s *mcpServer, a toolArgs) (args []string, stdin string, err error)
}

func mcpProp(typ, desc string) map[string]any {
	return map[string]any{"type": typ, "description": desc}
}

func newTool(name, desc string, props map[string]any, required []string,
	command func(*mcpServer, toolArgs) ([]string, string, error)) mcpTool {
	schema := map[string]any{"type": "object", "properties": props}
	if len(required) > 0 {
		schema["required"] = required
	}
	return mcpTool{name, desc, schema, map[string]any{"readOnlyHint": true, "destructiveHint": false}, command}
}

const pathDesc = "File or directory, relative to the directory the server was started for. Default: that directory."

var mcpTools = []mcpTool{
	newTool("check_compositions",
		"Check Crossplane Compositions for external-name mistakes that get cloud resources stuck or created twice. Give a path, or the YAML itself.",
		map[string]any{
			"path":   mcpProp("string", pathDesc),
			"yaml":   mcpProp("string", "The YAML of one or more Compositions, instead of a path."),
			"render": mcpProp("boolean", "Also render templated Compositions (function-go-templating). Needs a directory, the crossplane CLI and Docker, and runs the function images the files name."),
		}, nil,
		func(s *mcpServer, a toolArgs) ([]string, string, error) {
			if y := a.str("yaml"); y != "" {
				if a.str("path") != "" || a["render"] == true {
					return nil, "", errors.New("give either yaml or a path; render needs a path")
				}
				return []string{"lint", "-"}, y, nil
			}
			p, err := s.path(a.str("path"))
			if err != nil {
				return nil, "", err
			}
			if a["render"] == true {
				return []string{"lint", "--render", p}, "", nil
			}
			return []string{"lint", p}, "", nil
		}),
	newTool("rebuild_test",
		"Predict which cloud resources a rebuilt cluster finds again from Git, and which it creates twice, loses or gives a new password. Offline: contacts no cluster and no cloud. Can take minutes. Needs the crossplane CLI and Docker, and runs the function images the files name.",
		map[string]any{
			"path":   mcpProp("string", pathDesc),
			"claims": mcpProp("string", "Directory with the claims or composites that really run. Default: the examples next to the Compositions."),
			"env":    mcpProp("string", "An EnvironmentConfig file to use instead of the ones found."),
		}, nil,
		func(s *mcpServer, a toolArgs) ([]string, string, error) {
			p, err := s.path(a.str("path"))
			args := []string{"amnesia", p}
			for _, k := range []string{"claims", "env"} {
				if err == nil && a.str(k) != "" {
					var v string
					v, err = s.path(a.str(k))
					args = append(args, "--"+k+"="+v)
				}
			}
			return args, "", err
		}),
	newTool("find_stuck_resources",
		"List the Crossplane managed resources that are stuck in the cluster, why, and the recovery steps. Read-only.",
		map[string]any{
			"namespace":  mcpProp("string", "Only this namespace. Needed without cluster-wide read rights."),
			"kind":       mcpProp("string", "Only this kind, for example Subnet or subnets.ec2.aws.upbound.io."),
			"problem":    mcpProp("string", "Only these problems, comma separated: create-failed, create-pending, name-not-recorded, not-ready, not-synced, no-status, deleting, paused."),
			"match":      mcpProp("string", "Only resources whose name matches this glob."),
			"older_than": mcpProp("string", "Only problems older than this, for example 1h. Default 15m."),
		}, nil,
		func(s *mcpServer, a toolArgs) ([]string, string, error) {
			args := append([]string{"scan", "-v"}, s.contextFlag()...)
			for _, f := range [][2]string{{"namespace", "n"}, {"kind", "kind"}, {"problem", "problem"}, {"match", "match"}, {"older_than", "older-than"}} {
				args = append(args, a.flag(f[0], f[1])...)
			}
			return args, "", nil
		}),
	newTool("explain_stuck_resource",
		"Explain why one managed resource is stuck and print every recovery step with its command. A dry run: it changes nothing. A person runs the steps.",
		map[string]any{
			"resource":      mcpProp("string", "<kind>/<name>, for example subnets.ec2.aws.upbound.io/my-subnet."),
			"namespace":     mcpProp("string", "Namespace, for namespaced managed resources."),
			"external_name": mcpProp("string", "The real name or ID in the cloud, when known. It is only used in the printed steps."),
		}, []string{"resource"},
		func(s *mcpServer, a toolArgs) ([]string, string, error) {
			r, err := positional(a, "resource")
			args := append([]string{"fix", "-v", r}, s.contextFlag()...)
			args = append(args, a.flag("namespace", "n")...)
			return append(args, a.flag("external_name", "external-name")...), "", err
		}),
	newTool("import_terraform_state",
		"Turn a Terraform state file into Crossplane manifests that only observe the existing resources (Azure, AWS, GCP). Offline and applies nothing. Values marked sensitive are left out; never paste a state into the chat, give its path.",
		map[string]any{
			"path":            mcpProp("string", "The output of 'terraform show -json' or a terraform.tfstate file, relative to the directory the server was started for."),
			"types":           map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Only these Terraform types, for example azurerm_storage_account."},
			"namespace":       mcpProp("string", "Namespace for the resources. Default: default."),
			"provider_config": mcpProp("string", "Name of the provider config to use."),
			"region":          mcpProp("string", "AWS region for resources whose state does not name one."),
		}, []string{"path"},
		func(s *mcpServer, a toolArgs) ([]string, string, error) {
			if a.str("path") == "" {
				return nil, "", errors.New("path is required: the Terraform state file")
			}
			p, err := s.path(a.str("path"))
			args := []string{"import", p}
			types, _ := a["types"].([]any)
			for _, t := range types {
				if t, ok := t.(string); ok {
					args = append(args, "--type="+t)
				}
			}
			for _, f := range [][2]string{{"namespace", "n"}, {"provider_config", "provider-config"}, {"region", "region"}} {
				args = append(args, a.flag(f[0], f[1])...)
			}
			return args, "", err
		}),
	newTool("check_provider_upgrade",
		"Compare the managed resource kinds in the files with the Azure, AWS and GCP provider releases this tool knows: kinds and API versions that are gone, and kinds with a newer version. Offline.",
		map[string]any{"path": mcpProp("string", pathDesc)}, nil,
		func(s *mcpServer, a toolArgs) ([]string, string, error) {
			p, err := s.path(a.str("path"))
			return []string{"upgrade", p}, "", err
		}),
	newTool("find_known_failure",
		"Look up an error message from Crossplane, an upjet provider or Argo CD in a list of failures that were met and solved on real clusters: cause, fix and how it was established. Without a match it lists all titles.",
		map[string]any{"error": mcpProp("string", "The error message or the symptom, as literally as possible.")},
		[]string{"error"},
		func(s *mcpServer, a toolArgs) ([]string, string, error) {
			if a.str("error") == "" {
				return nil, "", errors.New("error is required: the message to look up")
			}
			return []string{"known", "-"}, a.str("error"), nil
		}),
}

func (s *mcpServer) contextFlag() []string {
	if s.context == "" {
		return nil
	}
	return []string{"--context=" + s.context}
}

func positional(a toolArgs, key string) (string, error) {
	v := a.str(key)
	if v == "" || strings.HasPrefix(v, "-") {
		return "", fmt.Errorf("%s is required and cannot start with a dash", key)
	}
	return v, nil
}

// path resolves p, links included, and refuses what is outside the server's directory.
func (s *mcpServer) path(p string) (string, error) {
	if !filepath.IsAbs(p) {
		p = filepath.Join(s.dir, p)
	}
	full, err := filepath.EvalSymlinks(p)
	if err != nil {
		return "", err
	}
	if rel, err := filepath.Rel(s.dir, full); err != nil || !filepath.IsLocal(rel) {
		return "", fmt.Errorf("%s is outside %s; the person can start the server with another --dir", p, s.dir)
	}
	return full, nil
}

func cmdMCP(args []string) int {
	fs := flag.NewFlagSet("mcp", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	dir := fs.String("dir", ".", "the only directory the tools may read")
	kctx := fs.String("context", "", "kubeconfig context (default: current)")
	if pos, err := parse(fs, args); err != nil || len(pos) != 0 {
		return badUsage("mcp", errOr(err, "mcp takes no arguments, only flags"))
	}
	root, err := realAbs(*dir)
	if err != nil {
		return fail(err)
	}
	if fi, err := os.Stat(root); err != nil || !fi.IsDir() {
		return badUsage("mcp", *dir+" is not a directory")
	}
	if root == filepath.Dir(root) {
		return badUsage("mcp", "refusing to open the whole disk to an assistant: pass --dir with the directory of your Compositions")
	}
	if fi, err := os.Stdin.Stat(); err == nil && fi.Mode()&os.ModeCharDevice != 0 {
		fmt.Fprintln(os.Stderr, "waiting for an MCP client on stdin; see '"+progName()+" help mcp' for how to connect one")
	}
	s := &mcpServer{dir: root, context: *kctx, out: os.Stdout, running: map[string]context.CancelFunc{}}
	if err := s.serve(os.Stdin); err != nil {
		return fail(err)
	}
	return 0
}

type mcpRequest struct {
	ID     json.RawMessage `json:"id"`
	Method string          `json:"method"`
	Params struct {
		ProtocolVersion string          `json:"protocolVersion"`
		Name            string          `json:"name"`
		Arguments       toolArgs        `json:"arguments"`
		RequestID       json.RawMessage `json:"requestId"`
		Meta            struct {
			ProgressToken any `json:"progressToken"`
		} `json:"_meta"`
	} `json:"params"`
}

// serve answers one JSON-RPC message per line until r ends. Tools run next to
// each other, so a client can still ping, or cancel a slow one.
func (s *mcpServer) serve(r io.Reader) error {
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	defer wg.Wait()
	defer cancel()
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64<<10), 8<<20)
	for sc.Scan() {
		if len(bytes.TrimSpace(sc.Bytes())) == 0 {
			continue
		}
		var req mcpRequest
		if err := json.Unmarshal(sc.Bytes(), &req); err != nil {
			s.replyError(json.RawMessage("null"), -32700, "cannot read the message: "+err.Error())
			continue
		}
		if req.ID == nil {
			if req.Method == "notifications/cancelled" {
				s.mu.Lock()
				if stop := s.running[string(req.Params.RequestID)]; stop != nil {
					stop()
				}
				s.mu.Unlock()
			}
			continue
		}
		switch req.Method {
		case "initialize":
			pv := req.Params.ProtocolVersion
			if !slices.Contains([]string{"2024-11-05", "2025-03-26", "2025-06-18", "2025-11-25"}, pv) {
				pv = "2025-11-25"
			}
			s.reply(req.ID, map[string]any{
				"protocolVersion": pv,
				"capabilities":    map[string]any{"tools": map[string]any{}},
				"serverInfo":      map[string]any{"name": "crossplane-doctor", "version": version},
				"instructions": "crossplane-doctor reads the user's Compositions, Terraform state and Crossplane cluster and says what is wrong. " +
					"It changes nothing. Show a recovery command to the user instead of running it, and never remove a finalizer or a create lock before the user has checked the resource in the cloud.",
			})
		case "ping":
			s.reply(req.ID, map[string]any{})
		case "tools/list":
			s.reply(req.ID, map[string]any{"tools": mcpTools})
		case "tools/call":
			i := slices.IndexFunc(mcpTools, func(t mcpTool) bool { return t.Name == req.Params.Name })
			if i < 0 {
				s.replyError(req.ID, -32602, "unknown tool: "+req.Params.Name)
				continue
			}
			tctx, stop := context.WithCancel(ctx)
			s.mu.Lock()
			s.running[string(req.ID)] = stop
			s.mu.Unlock()
			wg.Add(1)
			go func() {
				defer wg.Done()
				defer stop()
				text, isErr := s.call(tctx, mcpTools[i], req)
				s.mu.Lock()
				delete(s.running, string(req.ID))
				s.mu.Unlock()
				if tctx.Err() != nil {
					return // a cancelled request gets no answer
				}
				s.reply(req.ID, map[string]any{"content": []any{map[string]any{"type": "text", "text": text}}, "isError": isErr})
			}()
		default:
			s.replyError(req.ID, -32601, "method not found: "+req.Method)
		}
	}
	return sc.Err()
}

func (s *mcpServer) write(m map[string]any) {
	m["jsonrpc"] = "2.0"
	b, err := json.Marshal(m)
	if err != nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.out.Write(append(b, '\n'))
}

func (s *mcpServer) reply(id json.RawMessage, result any) {
	s.write(map[string]any{"id": id, "result": result})
}

func (s *mcpServer) replyError(id json.RawMessage, code int, msg string) {
	s.write(map[string]any{"id": id, "error": map[string]any{"code": code, "message": msg}})
}

// call runs the command of a tool. Findings (exit code 1) are a normal answer.
func (s *mcpServer) call(ctx context.Context, t mcpTool, req mcpRequest) (text string, isErr bool) {
	args, stdin, err := t.command(s, req.Params.Arguments)
	if err != nil {
		return "error: " + err.Error(), true
	}
	exe, err := os.Executable()
	if err != nil {
		return "error: " + err.Error(), true
	}
	cmd := exec.CommandContext(ctx, exe, args...)
	cmd.Args[0] = os.Args[0] // the name used in the commands it prints
	cmd.Dir = s.dir
	cmd.Stdin = strings.NewReader(stdin)
	cmd.WaitDelay = 5 * time.Second
	cmd.Env = childEnv(os.Environ())
	var stdout bytes.Buffer
	stderr := &progressWriter{}
	if token := req.Params.Meta.ProgressToken; token != nil {
		stderr.line = func(n int, l string) {
			s.write(map[string]any{"method": "notifications/progress",
				"params": map[string]any{"progressToken": token, "progress": n, "message": l}})
		}
	}
	cmd.Stdout, cmd.Stderr = &stdout, stderr
	err = cmd.Run()
	text = strings.TrimSpace(stdout.String() + "\n" + stderr.buf.String())
	if len(text) > mcpMaxText {
		text = strings.ToValidUTF8(text[:mcpMaxText], "") + fmt.Sprintf(
			"\n\n[Cut: this is the first %d KB of %d KB. Narrow the question, or run it in a terminal: %s %s]",
			mcpMaxText/1000, len(text)/1000, progName(), strings.Join(args, " "))
	}
	var exit *exec.ExitError
	if err != nil && !(errors.As(err, &exit) && exit.ExitCode() == 1) {
		return strings.TrimSpace(text + "\n" + "(" + err.Error() + ")"), true
	}
	return text, false
}

// childEnv drops the webhook: scan posts to Slack when it is set.
func childEnv(env []string) []string {
	return append(slices.DeleteFunc(env, func(e string) bool { return strings.HasPrefix(e, "SLACK_WEBHOOK_URL=") }),
		"NO_COLOR=1", "COLUMNS=160")
}

// progressWriter keeps everything and reports each full line.
type progressWriter struct {
	buf     bytes.Buffer // not embedded: its ReadFrom would bypass Write
	line    func(n int, l string)
	n, seen int
}

func (w *progressWriter) Write(p []byte) (int, error) {
	w.buf.Write(p)
	for w.line != nil {
		l, _, ok := bytes.Cut(w.buf.Bytes()[w.seen:], []byte("\n"))
		if !ok {
			break
		}
		w.seen += len(l) + 1
		w.n++
		w.line(w.n, string(l))
	}
	return len(p), nil
}
