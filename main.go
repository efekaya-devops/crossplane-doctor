// Command crossplane-doctor finds and explains stuck Crossplane managed resources.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	neturl "net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/tools/clientcmd"
)

var version = "dev"

var usage = usageText()

func main() {
	if len(os.Args) < 2 {
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	if os.Args[1] == "help" || os.Args[1] == "-h" || os.Args[1] == "--help" {
		if len(os.Args) > 2 {
			if h, ok := helpFor(os.Args[2]); ok {
				fmt.Print(h)
				return
			}
			fmt.Fprintf(os.Stderr, "no help for %q\n\n", os.Args[2])
			fmt.Fprint(os.Stderr, usage)
			os.Exit(2)
		}
		fmt.Print(usage)
		return
	}
	if h, ok := helpFor(os.Args[1]); ok && wantsHelp(os.Args[2:]) {
		fmt.Print(h)
		return
	}
	var code int
	switch args := os.Args[2:]; os.Args[1] {
	case "lint":
		code = cmdLint(args)
	case "scan":
		code = cmdScan(args)
	case "fix":
		code = cmdFix(args)
	case "amnesia":
		code = cmdAmnesia(args)
	case "import":
		code = cmdImport(args)
	case "explain":
		code = cmdExplain(args)
	case "upgrade":
		code = cmdUpgrade(args)
	case "known":
		code = cmdKnown(args)
	case "mcp":
		code = cmdMCP(args)
	case "hashid":
		code = cmdHashid(args)
	case "version", "--version":
		fmt.Println(version)
	default:
		fmt.Fprintf(os.Stderr, "error: unknown command %q\n\n", os.Args[1])
		fmt.Fprint(os.Stderr, usage)
		code = 2
	}
	os.Exit(code)
}

// parse allows flags after positional arguments, which flag.Parse does not.
func parse(fs *flag.FlagSet, args []string) ([]string, error) {
	var pos []string
	for {
		if err := fs.Parse(args); err != nil {
			return nil, hintFlag(fs.Name(), err)
		}
		if fs.NArg() == 0 {
			return pos, nil
		}
		pos = append(pos, fs.Arg(0))
		args = fs.Args()[1:]
	}
}

// hintFlag turns an unknown-flag error into one with a likely fix.
func hintFlag(cmd string, err error) error {
	name, ok := strings.CutPrefix(err.Error(), "flag provided but not defined: -")
	switch {
	case !ok:
		return err
	case name == "cluster" && cmd != "lint":
		return errors.New("unknown flag --cluster; did you mean --context?")
	case name == "older-than" && cmd == "fix":
		return errors.New("unknown flag --older-than; fix always considers every age; scan has --older-than")
	}
	return err
}

func fail(err error) int {
	fmt.Fprintln(os.Stderr, "error:", err)
	return 2
}

// multiFlag collects a repeatable string flag.
type multiFlag []string

func (m *multiFlag) String() string     { return strings.Join(*m, ",") }
func (m *multiFlag) Set(v string) error { *m = append(*m, v); return nil }

func cmdLint(args []string) int {
	fs := flag.NewFlagSet("lint", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	exPath := fs.String("exceptions", "", "override the identity dataset for the kinds it lists (optional)")
	var excludes multiFlag
	fs.Var(&excludes, "exclude", "leave out files or directories matching this glob (repeatable)")
	noGitignore := fs.Bool("no-gitignore", false, "also check files that .gitignore lists")
	listAll := fs.Bool("list", false, "with --render: list every rendered Composition, not only the failures")
	listOld := fs.Bool("v", false, "same as --list (older name)")
	allowEmpty := fs.Bool("allow-empty", false, "exit 0 even when nothing could be checked")
	format := fs.String("o", "text", "output format: text, github (workflow annotations) or sarif (code scanning)")
	baselineFileFlag := fs.String("baseline", "", "ignore the findings recorded in this file; only new ones count")
	writeBase := fs.String("write-baseline", "", "record the current findings in this file, then exit 0")
	doDiff := fs.Bool("diff", false, "show a diff that pins the unpinned external-names (nothing is written)")
	doFix := fs.Bool("fix", false, "fix the unpinned external-names in the files; shows the diff, add --apply to write it")
	doApply := fs.Bool("apply", false, "with --fix: write the changes to the files")
	doRender := fs.Bool("render", false, "also render the Compositions lint cannot read, with crossplane render (needs the crossplane CLI and Docker)")
	envFile := fs.String("env", "", "with --render: an EnvironmentConfig file to use instead of the ones found")
	doClashes := fs.Bool("clashes", false, "with --render: find composed resources that two composite kinds name the same")
	fromCluster := fs.Bool("cluster", false, "check the Compositions installed in the cluster instead of files")
	kctx := fs.String("context", "", "with --cluster: kubeconfig context (default: current)")
	pos, err := parse(fs, args)
	*doRender = *doRender || *doClashes
	if err == nil && *doRender && (*fromCluster || (len(pos) == 1 && pos[0] == "-")) {
		err = errors.New("--render works on a directory, not with --cluster or stdin")
	}
	doWrite := doApply
	*doWrite = *doApply
	if err == nil && *doWrite && !*doFix {
		err = errors.New("--apply only works together with --fix (to look first, use --diff)")
	}
	if err == nil && *doWrite && *doDiff {
		err = errors.New("--diff only shows the diff; to write the changes use --fix --apply")
	}
	*doFix = *doFix || *doDiff
	if err != nil || len(pos) > 1 || (*fromCluster && len(pos) != 0) {
		return badUsage("lint", errOr(err, "lint takes one path (a directory, a file, or - for stdin), or --cluster, not both"))
	}
	ex, err := loadExceptions(*exPath)
	if err != nil {
		return fail(err)
	}
	if *doFix {
		path := "."
		if len(pos) == 1 {
			path = pos[0]
		}
		switch {
		case *fromCluster:
			fmt.Fprintln(os.Stderr, "error: --diff and --fix edit files, and installed Compositions must never be edited; use them on the files in Git")
			return 2
		case *doRender:
			fmt.Fprintln(os.Stderr, "error: --diff and --fix work on the files, not together with --render")
			return 2
		case *doWrite && path == "-":
			fmt.Fprintln(os.Stderr, "error: --apply needs files; stdin has none to write (--diff prints the diff)")
			return 2
		}
		return runFix(path, ex, lintOptions{Exclude: excludes, NoGitignore: *noGitignore}, *doWrite)
	}
	var findings []lintFinding
	var skipped []string
	var outcomes []renderOutcome
	var clashNotes []string
	root := "."
	if len(pos) == 1 {
		root = pos[0]
	}
	switch {
	case *fromCluster:
		findings, skipped, err = lintCluster(*kctx, ex)
	default:
		path := "."
		if len(pos) == 1 {
			path = pos[0]
		} else {
			fmt.Fprintln(os.Stderr, "linting the current directory (pass a path to lint another one, or --cluster for the installed Compositions)")
		}
		opts := lintOptions{Exclude: excludes, NoGitignore: *noGitignore}
		findings, skipped, err = lintPathOpts(path, ex, opts)
		if err == nil && *doRender {
			if fi, serr := os.Stat(path); serr != nil || !fi.IsDir() {
				return badUsage("lint", "--render needs a directory")
			}
			var rerr error
			outcomes, _, rerr = lintRender(path, opts, ex, *envFile, os.Stderr)
			if rerr != nil {
				return fail(rerr)
			}
			findings, skipped = mergeRender(findings, skipped, outcomes, ex)
			if *doClashes {
				var cf []lintFinding
				if cf, clashNotes, rerr = lintClashes(path, opts, ex, *envFile, os.Stderr); rerr != nil {
					return fail(rerr)
				}
				findings = append(findings, cf...)
			}
		}
	}
	var unreadable []string
	for i := 0; i < len(skipped); {
		if strings.HasPrefix(skipped[i], fileSkip) {
			unreadable = append(unreadable, strings.TrimPrefix(skipped[i], fileSkip))
			skipped = slices.Delete(skipped, i, i+1)
			continue
		}
		i++
	}
	brokenComps := brokenCompositions(unreadable, root)
	addLines(findings)
	findings, suppressed, badIgnores := applyIgnores(findings)
	if *format != "text" && *format != "github" && *format != "sarif" {
		return badUsage("lint", "unknown output format "+strconv.Quote(*format)+" (want text, github or sarif)")
	}
	if *writeBase != "" {
		n, werr := writeBaseline(*writeBase, findings)
		if werr != nil {
			return fail(werr)
		}
		fmt.Printf("recorded %d finding(s) in %s. Commit it, then run lint --baseline %s so only new findings fail.\n", n, *writeBase, *writeBase)
		return 0
	}
	knownBase := 0
	if *baselineFileFlag != "" {
		var berr error
		if findings, knownBase, berr = applyBaseline(*baselineFileFlag, findings); berr != nil {
			return fail(berr)
		}
	}
	if *format != "text" {
		problems := 0
		for _, f := range findings {
			if !f.Maybe {
				problems++
			}
		}
		if *format == "github" {
			printGitHub(os.Stdout, findings)
		} else if serr := printSARIF(os.Stdout, findings); serr != nil {
			return fail(serr)
		}
		for _, n := range clashNotes {
			fmt.Fprintln(os.Stderr, "note:", n)
		}
		fmt.Fprintf(os.Stderr, "%d problem(s)%s\n", problems, map[bool]string{true: fmt.Sprintf(", %d already in the baseline", knownBase), false: ""}[knownBase > 0])
		if problems > 0 {
			return 1
		}
		if brokenComps > 0 {
			fmt.Fprintf(os.Stderr, "error: %d Composition file(s) are not valid YAML and were not checked\n", brokenComps)
			return 2
		}
		if linted == 0 && !*allowEmpty {
			fmt.Fprintln(os.Stderr, "error: nothing was checked, so a pass would mean nothing. Pass --allow-empty if that is expected")
			return 2
		}
		return 0
	}
	st := newStyle(os.Stdout)
	problems := printLintReport(os.Stdout, st, findings, skipped, linted, *doRender)
	printRenderSummary(os.Stdout, st, outcomes, *listAll || *listOld)
	if len(unreadable) > 0 {
		fmt.Fprintln(os.Stdout)
		fmt.Fprintln(os.Stdout, wrap(fmt.Sprintf("%d file(s) skipped because they are not valid YAML (listed under Notes), so nothing in them was checked.", len(unreadable)), st.red("✗")+" ", "  ", termWidth()))
	}
	var notes []string
	if knownBase > 0 {
		notes = append(notes, fmt.Sprintf("%d finding(s) already in the baseline %s are not counted", knownBase, *baselineFileFlag))
	}
	if suppressed > 0 {
		notes = append(notes, fmt.Sprintf("%d finding(s) accepted on purpose with `# xdoc:ignore <rule> -- <reason>`", suppressed))
	}
	notes = append(notes, badIgnores...)
	notes = append(notes, clashNotes...)
	for _, u := range unreadable {
		notes = append(notes, "skipped, not valid YAML: "+u)
	}
	if lintIgnored > 0 {
		notes = append(notes, fmt.Sprintf("left out %d file(s) listed in .gitignore or --exclude (--no-gitignore includes the ignored ones)", lintIgnored))
	}
	if len(notes) > 0 {
		fmt.Fprintln(os.Stdout)
		fmt.Fprintln(os.Stdout, st.bold("Notes"))
		for _, n := range notes {
			fmt.Fprintln(os.Stdout, wrap(n, "  - ", "    ", termWidth()))
		}
	}
	if err != nil {
		return fail(err)
	}
	if problems > 0 {
		return 1
	}
	renderFailed := 0
	for _, o := range outcomes {
		if o.Err != nil && !errors.Is(o.Err, errNoExample) {
			renderFailed++
		}
	}
	switch {
	case brokenComps > 0:
		fmt.Fprintf(os.Stderr, "error: %d Composition file(s) are not valid YAML and were not checked, so the result is incomplete\n", brokenComps)
		return 2
	case renderFailed > 0:
		fmt.Fprintf(os.Stderr, "error: %d Composition(s) could not be rendered, so the result is incomplete. The reason for each is listed above under \"crossplane render\"\n", renderFailed)
		return 2
	case linted == 0 && !*allowEmpty:
		fmt.Fprintln(os.Stderr, "error: nothing was checked, so a pass would mean nothing. Pass --allow-empty if that is expected")
		return 2
	}
	return 0
}

type mrType struct {
	gvr            schema.GroupVersionResource
	kind, singular string
	namespaced     bool
}

func (t mrType) target(u *unstructured.Unstructured) string {
	s := t.gvr.Resource + "." + t.gvr.Group + "/" + u.GetName()
	if t.namespaced {
		s += " -n " + u.GetNamespace()
	}
	return s
}

// kube returns a client for the kubeconfig context kctx (default: current),
// and a short description of the cluster it points at, for messages.
func kube(kctx string) (dynamic.Interface, clusterInfo, error) {
	cc := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(
		clientcmd.NewDefaultClientConfigLoadingRules(),
		&clientcmd.ConfigOverrides{CurrentContext: kctx})
	cfg, err := cc.ClientConfig()
	if err != nil {
		return nil, clusterInfo{}, err
	}
	cfg.QPS, cfg.Burst = 200, 400 // providers install hundreds of CRDs; the server's own flow control still protects it
	dc, err := dynamic.NewForConfig(cfg)
	disc, derr := discovery.NewDiscoveryClientForConfig(cfg)
	if err == nil {
		err = derr
	}
	name := kctx
	if raw, rerr := cc.RawConfig(); rerr == nil && name == "" {
		name = raw.CurrentContext
	}
	return dc, clusterInfo{Context: name, Host: cfg.Host, disc: disc}, err
}

// clusterInfo says which cluster a client points at.
type clusterInfo struct {
	Context, Host string
	disc          discovery.DiscoveryInterface
}

func (c clusterInfo) String() string { return "context " + c.Context + ", " + c.Host }

const needsRights = "Reading managed resources (scan, fix) and Compositions (lint --cluster) usually needs platform-admin rights; " +
	"a namespace-only user can try -n NAMESPACE (see the Permissions section of the README)."

const needsPatchRights = "Applying a fix needs permission to patch managed resources, which usually means a platform admin. " +
	"Hand these steps, or the plan file, to someone who has it."

// clusterErr explains a failed API call in terms the user can act on.
func clusterErr(err error, cluster clusterInfo) error {
	switch {
	case apierrors.IsUnauthorized(err):
		return fmt.Errorf("not logged in on %s: %w\nYour credentials are missing or expired. Log in again (for AKS: az login, then kubelogin), or pick another cluster with --context", cluster, err)
	case apierrors.IsForbidden(err):
		return fmt.Errorf("your user is not allowed to do this on %s: %w\n%s", cluster, err, needsRights)
	case apierrors.IsNotFound(err) || apierrors.IsTimeout(err) || apierrors.IsServerTimeout(err):
		return err
	}
	var status apierrors.APIStatus
	if errors.As(err, &status) {
		return err
	}
	// A failed discovery lists every API group; the first reason is enough.
	if msg := err.Error(); len(msg) > 240 {
		err = errors.New(msg[:240] + "… (cut; the same error repeats for the other API groups)")
	}
	return fmt.Errorf("cannot reach the cluster (%s): %w\nIs it running? Check `kubectl get nodes`, or pick another cluster with --context", cluster, err)
}

// managedTypes returns every resource type in the "managed" category, the
// same set `kubectl get managed` lists. It uses API discovery, which every
// authenticated user may call, so it works without permission to list CRDs.
func managedTypes(ctx context.Context, c clusterInfo) ([]mrType, error) {
	lists, err := c.disc.ServerPreferredResources()
	if len(lists) == 0 && err != nil {
		return nil, err
	}
	var out []mrType
	for _, l := range lists {
		gv, perr := schema.ParseGroupVersion(l.GroupVersion)
		if perr != nil {
			continue
		}
		for _, r := range l.APIResources {
			if strings.Contains(r.Name, "/") || !slices.Contains(r.Categories, "managed") {
				continue
			}
			out = append(out, mrType{gvr: gv.WithResource(r.Name), kind: r.Kind, singular: r.SingularName, namespaced: r.Namespaced})
		}
	}
	return out, nil
}

// scanProgress tells the user the scan is working: a live counter on a
// terminal, a line every 10 s otherwise (logs, CI). It prints nothing for a
// scan that finishes within 2 s. The returned func stops it.
func scanProgress(w *os.File, done *atomic.Int64, total int) (stop func()) {
	tty := false
	if fi, err := w.Stat(); err == nil {
		tty = fi.Mode()&os.ModeCharDevice != 0
	}
	quit, finished := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(finished)
		start := time.Now()
		every := 10 * time.Second
		if tty {
			every = 500 * time.Millisecond
		}
		t := time.NewTicker(every)
		defer t.Stop()
		shown := false
		for {
			select {
			case <-quit:
				if shown && tty {
					fmt.Fprint(w, "\r\x1b[K")
				}
				return
			case <-t.C:
				if time.Since(start) < 2*time.Second {
					continue
				}
				shown = true
				msg := fmt.Sprintf("still scanning: %d of %d resource types listed (%ds)", done.Load(), total, int(time.Since(start).Seconds()))
				if tty {
					fmt.Fprint(w, "\r\x1b[K"+msg)
				} else {
					fmt.Fprintln(w, msg)
				}
			}
		}
	}()
	return func() { close(quit); <-finished }
}

func cmdScan(args []string) int {
	fs := flag.NewFlagSet("scan", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	olderThan := fs.Duration("older-than", 15*time.Minute, "only report problems older than this")
	webhook := fs.String("slack-webhook", os.Getenv("SLACK_WEBHOOK_URL"), "post a summary to this Slack incoming webhook (default $SLACK_WEBHOOK_URL)")
	kctx := fs.String("context", "", "kubeconfig context (default: current)")
	kind := fs.String("kind", "", "only this kind (Subnet, subnets, subnets.ec2.aws.upbound.io)")
	nsFilter := fs.String("n", "", "only resources in this namespace")
	problems := fs.String("problem", "", "only resources with one of these problems, comma separated (create-failed,create-pending,...)")
	glob := fs.String("match", "", "only resources whose name matches this glob (my-app-*)")
	planOut := fs.String("write-plan", "", "also write the stuck resources to this plan file, to edit and use with 'fix --file'")
	isVerbose := verboseFlag(fs)
	if pos, err := parse(fs, args); err != nil || len(pos) != 0 {
		return badUsage("scan", errOr(err, "scan takes no arguments, only flags"))
	}
	verbose = isVerbose()
	sty := newStyle(os.Stdout)
	flt := filter{kind: *kind, ns: *nsFilter, glob: *glob}
	if *problems != "" {
		flt.problems = strings.Split(*problems, ",")
	}
	dc, cluster, err := kube(*kctx)
	if err != nil {
		return fail(err)
	}
	fmt.Fprintf(os.Stderr, "scanning %s\n", cluster)
	ctx := context.Background()
	mrTypes, err := managedTypes(ctx, cluster)
	if err != nil {
		return fail(clusterErr(err, cluster))
	}
	if len(mrTypes) == 0 {
		return fail(fmt.Errorf("no Crossplane managed resource types found on %s; is Crossplane with a provider installed on this cluster?", cluster))
	}

	now := time.Now()
	var summary []string
	listFailed, listed, considered := 0, 0, 0
	var forbidden []string
	var planEntries []planEntry
	planHints := map[int]string{}
	// List the types concurrently (a cluster can have 1000+); report in the original order.
	type listed1 struct {
		t    mrType
		list *unstructured.UnstructuredList
		err  error
	}
	var todo []*listed1
	for _, t := range mrTypes {
		if !flt.typeMatches(t) {
			continue
		}
		if flt.ns != "" && !t.namespaced {
			continue // cluster-scoped types have no namespace
		}
		todo = append(todo, &listed1{t: t})
	}
	var wg sync.WaitGroup
	var done atomic.Int64
	stopProgress := scanProgress(os.Stderr, &done, len(todo))
	sem := make(chan struct{}, 16)
	for _, j := range todo {
		wg.Add(1)
		sem <- struct{}{}
		go func(j *listed1) {
			defer wg.Done()
			defer func() { <-sem }()
			j.list, j.err = dc.Resource(j.t.gvr).Namespace(flt.ns).List(ctx, metav1.ListOptions{})
			done.Add(1)
		}(j)
	}
	wg.Wait()
	stopProgress()
	for _, j := range todo {
		t, list, err := j.t, j.list, j.err
		considered++
		if err == nil {
			listed++
		}
		if err != nil {
			listFailed++
			if apierrors.IsForbidden(err) {
				forbidden = append(forbidden, t.gvr.Resource+"."+t.gvr.Group)
			} else {
				fmt.Fprintf(os.Stderr, "warning: list %s: %v\n", t.gvr, err)
			}
			continue
		}
		for i := range list.Items {
			u := &list.Items[i]
			probs := classify(u, now, *olderThan)
			if len(probs) == 0 {
				continue
			}
			codes := make([]string, len(probs))
			for i, p := range probs {
				codes[i] = p.Code
			}
			if !flt.resourceMatches(t, u.GetName(), u.GetNamespace(), codes) {
				continue
			}
			target := t.target(u)
			rec, _ := lookupRecord(u.GetAPIVersion(), u.GetKind())
			en := externalName(u, "", rec)
			needsID := en == "" && has(probs, "create-failed", "create-pending", "name-not-recorded")
			if verbose {
				fmt.Println(sty.bold(target))
				for _, p := range probs {
					fmt.Println(wrap(p.Detail, fmt.Sprintf("  %-15s ", p.Code), strings.Repeat(" ", 18), termWidth()))
				}
				for _, f := range knownFor(u) {
					fmt.Println(wrap(f.Title+": "+f.url(), "  known failure   ", strings.Repeat(" ", 18), termWidth()))
				}
			} else {
				fmt.Println(sty.bold(target) + "  " + strings.Join(codes, " · "))
			}
			entry := planEntry{Resource: t.gvr.Resource + "." + t.gvr.Group + "/" + u.GetName(), Problems: codes, ExternalName: en}
			if t.namespaced {
				entry.Namespace = u.GetNamespace()
			}
			if en == "" {
				if hs := lookupHints(rec); len(hs) > 0 {
					planHints[len(planEntries)] = hs[0].Cmd
				}
			}
			planEntries = append(planEntries, entry)
			if verbose {
				fmt.Println("  recovery (run `" + progName() + " fix " + target + "` for the commands):")
				for _, s := range recoverySteps(probs, target, en, rec, now) {
					fmt.Println(wrap(firstSentence(s.Title), fmt.Sprintf("    %-15s ", stepLabel(s.Kind, false)), strings.Repeat(" ", 20), termWidth()))
				}
				if needsID {
					fmt.Println(wrap("needs you: the ID of the cloud resource (xdoc cannot guess it). Find it, then run: "+nextCmd(target, true), "    ", "    ", termWidth()))
				}
			} else {
				switch {
				case needsID:
					fmt.Println(wrap("needs the cloud ID: find it, then run  "+nextCmd(target, true), "  → ", "    ", termWidth()))
				case has(probs, "create-failed", "create-pending", "name-not-recorded", "paused"):
					fmt.Println("  → " + nextCmd(target, false) + "   (leave out --apply to preview)")
				case has(probs, "deleting"):
					fmt.Println("  → " + progName() + " fix " + target + "   (shows the steps)")
				default:
					fmt.Println("  → kubectl describe " + target + "   (read the conditions and events)")
				}
			}
			fmt.Println()
			summary = append(summary, fmt.Sprintf("`%s`: %s", target, strings.Join(codes, ", ")))
		}
	}
	fmt.Printf("%d of %d managed resource type(s) checked, %d stuck resource(s) found\n", listed, considered, len(summary))
	if !verbose && len(summary) > 0 {
		fmt.Println("Add -v for the causes and every step.")
	}
	if len(forbidden) > 0 {
		eg := forbidden
		if len(eg) > 3 {
			eg = eg[:3]
		}
		hint := "Ask a platform admin to run it"
		if flt.ns == "" {
			hint = "Try -n NAMESPACE, or ask a platform admin to run it"
		}
		fmt.Fprintf(os.Stderr, "warning: you are not allowed to list %d of the %d resource type(s) (for example %s), so those were not checked. %s.\n",
			len(forbidden), considered, strings.Join(eg, ", "), hint)
	}
	if listFailed > 0 {
		fmt.Fprintf(os.Stderr, "error: %d resource type(s) could not be listed, so the result is incomplete\n", listFailed)
	}
	if *planOut != "" && len(planEntries) > 0 {
		if err := writePlan(*planOut, cluster, planEntries, planHints); err != nil {
			return fail(err)
		}
		fmt.Printf("wrote a plan with %d resource(s) to %s. Edit it, then run: %s fix --file %s\n", len(planEntries), *planOut, progName(), *planOut)
	}
	if len(summary) == 0 {
		if listFailed > 0 {
			return 2
		}
		return 0
	}
	if *webhook != "" {
		text := fmt.Sprintf("*crossplane-doctor: %d stuck managed resource(s)*\n• %s", len(summary), strings.Join(summary, "\n• "))
		if err := postSlack(*webhook, text); err != nil {
			fmt.Fprintln(os.Stderr, "warning: slack post failed:", err)
		}
	}
	return 1
}

func postSlack(url, text string) error {
	body, _ := json.Marshal(map[string]string{"text": text})
	resp, err := (&http.Client{Timeout: 10 * time.Second}).Post(url, "application/json", bytes.NewReader(body))
	if err != nil {
		// The URL is the secret; *url.Error repeats it.
		var ue *neturl.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		return err
	}
	resp.Body.Close()
	if resp.StatusCode >= 300 {
		return errors.New(resp.Status)
	}
	return nil
}

func resolveType(mrTypes []mrType, arg string) (mrType, error) {
	arg = strings.ToLower(arg)
	var hits []mrType
	for _, t := range mrTypes {
		for _, n := range []string{strings.ToLower(t.kind), t.gvr.Resource, t.singular} {
			if arg == n || arg == n+"."+t.gvr.Group {
				hits = append(hits, t)
				break
			}
		}
	}
	switch len(hits) {
	case 1:
		return hits[0], nil
	case 0:
		return mrType{}, fmt.Errorf("no managed resource type matches %q", arg)
	}
	var names []string
	for _, h := range hits {
		names = append(names, h.gvr.Resource+"."+h.gvr.Group)
	}
	return mrType{}, fmt.Errorf("%q is ambiguous, use one of: %s", arg, strings.Join(names, ", "))
}

// fixer holds what fixing one or many resources shares.
// verbose selects the long output of scan and fix (-v, --verbose).
var verbose bool

func verboseFlag(fs *flag.FlagSet) func() bool {
	a := fs.Bool("v", false, "show the causes and every step")
	b := fs.Bool("verbose", false, "same as -v")
	return func() bool { return *a || *b }
}

// firstSentence is the part of a step title before ". ", without its final dot or colon.
func firstSentence(s string) string {
	first, _, _ := strings.Cut(s, ". ")
	return strings.TrimRight(first, ".:")
}

// nextCmd is the one command to run next for a stuck resource.
func nextCmd(target string, needsID bool) string {
	if needsID {
		return progName() + " fix " + target + " --external-name '<the ID>' --apply"
	}
	return progName() + " fix " + target + " --apply"
}

type fixer struct {
	dc           dynamic.Interface
	mrTypes      []mrType
	cluster      clusterInfo
	apply        bool
	now          time.Time
	rmFinalizers bool // --remove-finalizers
	explicit     bool // --external-name was given on the command line

	sawApply, sawLast bool // some step run so far is [xdoc does] / needs --remove-finalizers
}

// dryRunLine closes a dry run, naming only the flags that would change something.
func (f *fixer) dryRunLine() string {
	switch {
	case f.sawApply && f.sawLast:
		return "Dry run: nothing changed. --apply performs the [xdoc does] steps; add --remove-finalizers for the one marked [xdoc does, only with --remove-finalizers]."
	case f.sawLast:
		return "Dry run: nothing changed. --apply alone changes nothing here; the only [xdoc does] step needs --apply --remove-finalizers (it deletes finalizers: read its warning first)."
	case f.sawApply:
		return "Dry run: nothing changed. --apply performs the [xdoc does] steps."
	}
	return "Dry run: nothing changed, and --apply would change nothing: every step is for you (see [you do] and [you, then xdoc])."
}

type fixResult int

const (
	fixDone     fixResult = iota // steps printed (dry run) or performed
	fixNothing                   // the resource is not stuck (any more)
	fixNoName                    // needs an external-name that was not given
	fixNoAction                  // --apply ran, but no step of xdoc applies to this problem
	fixFailed
)

// fixOne prints the recovery steps for one resource and, with apply, performs
// the Kubernetes-side ones. allowFinalizers permits the last-resort step.
func (f *fixer) fixOne(ctx context.Context, typeArg, name, ns, extName string, allowFinalizers bool) (fixResult, error) {
	t, err := resolveType(f.mrTypes, typeArg)
	if err != nil {
		return fixFailed, err
	}
	if t.namespaced && ns == "" {
		return fixFailed, fmt.Errorf("%s is namespaced: pass -n", t.kind)
	}
	if !t.namespaced {
		ns = ""
	}
	client := f.dc.Resource(t.gvr).Namespace(ns)
	u, err := client.Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsForbidden(err) {
		return fixFailed, fmt.Errorf("your user is not allowed to read %s.%s/%s: %w\n%s", t.gvr.Resource, t.gvr.Group, name, err, needsRights)
	}
	if err != nil {
		return fixFailed, err
	}

	target := t.target(u)
	probs := classify(u, f.now, 0)
	sty := newStyle(os.Stdout)
	fmt.Printf("%s %s\n", sty.bold(target), sty.dim("("+f.cluster.String()+")"))
	if len(probs) == 0 {
		fmt.Println("  nothing stuck found")
		return fixNothing, nil
	}
	if verbose {
		for _, p := range probs {
			fmt.Println(wrap(p.Detail, fmt.Sprintf("  %-15s ", p.Code), strings.Repeat(" ", 18), termWidth()))
		}
	} else {
		codes := make([]string, len(probs))
		for i, p := range probs {
			codes[i] = p.Code
		}
		fmt.Println("  " + strings.Join(codes, " · "))
	}
	rec, _ := lookupRecord(u.GetAPIVersion(), u.GetKind())
	en := externalName(u, extName, rec)
	steps := recoverySteps(probs, target, en, rec, f.now)
	if f.explicit && !slices.ContainsFunc(steps, func(s step) bool { return strings.Contains(s.Patch, annExtName) }) {
		if s, ok := setNameStep(u, target, extName, f.now); ok {
			steps = append(steps, s)
		}
	}
	for _, s := range steps {
		f.sawApply = f.sawApply || s.Kind == "apply"
		f.sawLast = f.sawLast || s.Kind == "last-resort"
	}
	if verbose {
		fmt.Println("\n" + sty.bold("Steps"))
		fmt.Println(wrap(stepLegend, "", "", termWidth()) + "\n")
		for i, s := range steps {
			prefix := fmt.Sprintf("  %d. [%s] ", i+1, stepLabel(s.Kind, true))
			fmt.Println(wrap(s.Title, prefix, strings.Repeat(" ", len(prefix)), termWidth()))
			if s.Cmd != "" {
				fmt.Println(strings.Repeat(" ", len(prefix)) + sty.dim("$") + " " + s.Cmd)
			}
			if i < len(steps)-1 {
				fmt.Println()
			}
		}
		if rec != nil && len(rec.KnownIssues) > 0 {
			fmt.Println("\nKnown upstream issues:")
			for _, ki := range rec.KnownIssues {
				fmt.Printf("  %s (%s)\n", ki.URL, ki.State)
			}
		}
	} else if !f.apply {
		fmt.Println()
		n := 0
		for _, s := range steps {
			if s.More {
				continue
			}
			n++
			prefix := fmt.Sprintf("  %d. %-14s ", n, stepLabel(s.Kind, false))
			fmt.Println(wrap(firstSentence(s.Title), prefix, strings.Repeat(" ", len(prefix)), termWidth()))
			if s.Cmd != "" && s.Kind == "check" {
				fmt.Println(strings.Repeat(" ", len(prefix)) + sty.dim("$") + " " + s.Cmd)
			}
		}
		if rec != nil && len(rec.KnownIssues) > 0 {
			fmt.Printf("\n  known issue: %s\n", rec.KnownIssues[0].URL)
		}
	}
	result := fixDone
	if en == "" && has(probs, "create-failed", "create-pending", "name-not-recorded") {
		result = fixNoName
	}
	if has(probs, "create-failed", "create-pending") {
		rec0, _ := lookupRecord(u.GetAPIVersion(), u.GetKind())
		printOrigin(os.Stdout, sty, findOrigin(ctx, f.cluster, f.dc, u), rec0)
	}
	if allowed, ok := canI(ctx, f.dc, "patch", t.gvr, ns, name); ok && !allowed {
		msg := fmt.Sprintf("your user is not allowed to patch %s. %s", target, needsPatchRights)
		if f.apply {
			return fixFailed, errors.New(msg)
		}
		fmt.Println("\nwarning:", msg, "--apply would fail.")
	}
	if !f.apply {
		return result, nil
	}

	fmt.Println()
	for _, p := range probs {
		if p.NameTaken {
			fmt.Println("warning: the name looks taken by another owner, so the retry will probably fail the same way.")
			break
		}
	}
	unwedged, patched := false, 0
	for _, s := range steps {
		if s.Patch == "" {
			continue
		}
		if s.Kind == "last-resort" {
			if !allowFinalizers {
				fmt.Println("skipped (needs --remove-finalizers):", s.Cmd)
				continue
			}
			if unwedged {
				fmt.Println("skipped: the provider can act again now; give it a few minutes to delete the resource itself, then re-run if it is still stuck")
				continue
			}
		}
		if _, err := client.Patch(ctx, name, types.MergePatchType, []byte(s.Patch), metav1.PatchOptions{}); err != nil {
			return fixFailed, err
		}
		if verbose {
			fmt.Println("done:", s.Cmd)
		} else {
			fmt.Println("done: " + firstSentence(s.Title))
		}
		patched++
		unwedged = unwedged || s.Kind == "apply"
	}
	if patched == 0 {
		fmt.Println("Nothing was changed: no step of " + progName() + " applies to this problem. Follow the [you do] steps (-v shows them).")
		return fixNoAction, nil
	}
	if !verbose && unwedged {
		fmt.Println("Next: kubectl get " + target + " -w   (the provider reconciles; Ready should turn True)")
	}
	return result, nil
}

func cmdFix(args []string) int {
	fs := flag.NewFlagSet("fix", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	ns := fs.String("n", "", "namespace (namespaced managed resources only)")
	apply := fs.Bool("apply", false, "perform the apply steps (default: dry run)")
	rmFinalizers := fs.Bool("remove-finalizers", false, "with --apply, also perform the last-resort finalizer removal")
	extName := fs.String("external-name", "", "the cloud resource's real name or ID (default: derived from the object)")
	kctx := fs.String("context", "", "kubeconfig context (default: current)")
	file := fs.String("file", "", "fix every resource in this plan file (made by 'scan --write-plan')")
	isVerbose := verboseFlag(fs)
	pos, err := parse(fs, args)
	verbose = isVerbose()
	switch {
	case err != nil:
		return badUsage("fix", err.Error())
	case *file != "" && (len(pos) != 0 || *ns != "" || *extName != ""):
		return badUsage("fix", "with --file, name the resources in the file, not on the command line")
	case *file == "" && (len(pos) != 1 || !strings.Contains(pos[0], "/")):
		return badUsage("fix", "fix needs <kind>/<name>, for example subnets.ec2.aws.upbound.io/my-subnet, or --file PLAN")
	}
	var plan planFile
	if *file != "" {
		if plan, err = readPlan(*file); err != nil {
			return fail(err)
		}
	}
	dc, cluster, err := kube(*kctx)
	if err != nil {
		return fail(err)
	}
	if *file != "" && plan.Cluster.Server != cluster.Host {
		return fail(fmt.Errorf("the plan was made for %s (context %s) but this is %s; "+
			"nothing was changed. Pick that cluster with --context, or make a new plan with scan --write-plan",
			plan.Cluster.Server, plan.Cluster.Context, cluster))
	}
	ctx := context.Background()
	mrTypes, err := managedTypes(ctx, cluster)
	if err != nil {
		return fail(clusterErr(err, cluster))
	}
	f := &fixer{dc: dc, mrTypes: mrTypes, cluster: cluster, apply: *apply, now: time.Now(), rmFinalizers: *rmFinalizers, explicit: *extName != ""}
	if id, changes := normalizeAzureID(*extName); len(changes) > 0 {
		*extName = id
		fmt.Printf("note: changed %s in the ID\n", strings.Join(changes, ", "))
	}

	if *file == "" {
		typeArg, name, _ := strings.Cut(pos[0], "/")
		res, err := f.fixOne(ctx, typeArg, name, *ns, *extName, *rmFinalizers)
		if err != nil {
			return fail(err)
		}
		tgt := pos[0]
		if *ns != "" {
			tgt += " -n " + *ns
		}
		if res == fixNoAction {
			return 1
		}
		if res == fixNoName {
			if verbose {
				fmt.Println("\n" + wrap("Nothing was changed"+map[bool]string{true: "", false: " (dry run)"}[*apply]+": the cloud assigns this resource's ID, so "+progName()+" cannot guess the external-name. Look the ID up (step 3), then run:", "", "", termWidth()))
				fmt.Printf("  %s fix %s --external-name '<the ID>' --apply\n", progName(), tgt)
			} else {
				fmt.Println("\n" + wrap("Nothing was changed: only you can find the ID. Next, with the real ID:", "", "", termWidth()))
				fmt.Println("  " + nextCmd(tgt, true))
			}
			return 1
		}
		if !*apply && res != fixNothing {
			if verbose {
				fmt.Println("\n" + f.dryRunLine())
			} else if f.sawApply || f.sawLast {
				fmt.Println("\nDry run, nothing changed. Next:  " + nextCmd(tgt, false) + "   (-v for the full steps)")
			} else {
				fmt.Println("\nDry run, nothing changed. Every step here is for you (-v for the full steps).")
			}
		}
		return 0
	}

	counts := map[fixResult]int{}
	for i, e := range plan.Resources {
		if i > 0 {
			fmt.Println(strings.Repeat("-", 60))
		}
		typeArg, name, _ := strings.Cut(e.Resource, "/")
		res, err := f.fixOne(ctx, typeArg, name, e.Namespace, e.ExternalName, e.RemoveFinalizers && *rmFinalizers)
		if err != nil {
			fmt.Fprintf(os.Stderr, "error: %s: %v\n", e.Resource, err)
		}
		counts[res]++
	}
	verb := "planned"
	if *apply {
		verb = "fixed"
	}
	fmt.Printf("\n%d resource(s) in the plan: %d %s, %d not stuck any more, %d need an externalName, %d with no automatic step, %d failed\n",
		len(plan.Resources), counts[fixDone], verb, counts[fixNothing], counts[fixNoName], counts[fixNoAction], counts[fixFailed])
	if !*apply {
		fmt.Println(f.dryRunLine())
	}
	switch {
	case counts[fixFailed] > 0:
		return 2
	case counts[fixNoName] > 0, counts[fixNoAction] > 0:
		return 1
	}
	return 0
}

// brokenCompositions counts unreadable files that look like Compositions.
// Helm templates are not YAML either and are fine to skip; a Composition is not.
func brokenCompositions(unreadable []string, root string) int {
	n := 0
	for _, u := range unreadable {
		p, _, _ := strings.Cut(u, ": ")
		b, err := os.ReadFile(p)
		if err != nil {
			b, err = os.ReadFile(filepath.Join(root, p))
		}
		if err == nil && regexp.MustCompile(`(?m)^kind:\s*Composition\b`).Match(b) {
			n++
		}
	}
	return n
}
