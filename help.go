package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// progName is how the user typed the command: "kubectl crossplane-doctor"
// when run as a kubectl plugin (the binary is kubectl-crossplane_doctor).
func progName() string {
	base := strings.TrimSuffix(filepath.Base(os.Args[0]), ".exe")
	if rest, ok := strings.CutPrefix(base, "kubectl-"); ok {
		return "kubectl " + strings.ReplaceAll(rest, "_", "-")
	}
	return base
}

func render(s string) string { return strings.ReplaceAll(s, "{p}", progName()) }

// usage is the short overview printed on no arguments, `help` and bad usage.
func usageText() string {
	s := `crossplane-doctor finds and explains stuck Crossplane managed resources.

Usage: {p} <command> [flags]

Commands:
  scan      list stuck managed resources in the current cluster (read-only)
  fix       print, or with --apply perform, the steps to unstick one resource
  lint      check Compositions (files, or --cluster) for external-name problems
  amnesia   predict which cloud resources come back if the cluster is lost
  import    turn a Terraform state into read-only Crossplane resources (offline)
  upgrade   compare the kinds you use with a newer provider release (offline)
  explain   show how a kind's external-name works (offline)
  known     look up an error message in the list of known failures (offline)
  hashid    compute a cloud ID that Terraform derives by hashing (offline)
  mcp       answer questions from an AI assistant (MCP server, read-only)
  version   print the version (also --version)

Run '{p} help <command>' for what a command does, its flags and examples.

Permissions: scan, fix and lint --cluster read the cluster, and fix --apply
changes it. That usually needs platform-admin rights. lint on files, amnesia,
import, upgrade, explain, known and hashid work offline for anyone.

Exit codes: 0 nothing found, 1 findings, 2 error.
`
	if strings.HasPrefix(progName(), "kubectl ") {
		s += `
Tip: shorter ways to type this.
  alias kxd='kubectl crossplane-doctor'                  # then: kxd scan
  ln -s "${KREW_ROOT:-$HOME/.krew}/bin/kubectl-crossplane_doctor" \
        "${KREW_ROOT:-$HOME/.krew}/bin/kubectl-xdoc"     # then: kubectl xdoc scan
`
	}
	return render(s)
}

var helpTexts = map[string]string{
	"scan": `scan: list stuck managed resources

Usage: {p} scan [--older-than 15m] [--slack-webhook URL] [--context NAME]
                [--kind K] [-n NAMESPACE] [--problem P,...] [--match GLOB]
                [--write-plan FILE]

Looks at every managed resource in the cluster (the set 'kubectl get managed'
shows) and reports the ones that are stuck, with the recovery steps for each.
Read-only: it changes nothing and never calls a cloud API.

Needs: permission to list the managed resources, cluster-wide (the crossplane-view
ClusterRole has it), or in one namespace with -n. That is usually a platform
admin. Without it you get a warning per missing permission and exit code 2.

Problems it reports:
  create-failed      an external create failed and none succeeded after it
  create-pending     a create started and never recorded a result (the lock)
  name-not-recorded  the create succeeded but the external-name was never recorded
  not-ready          Ready=False for longer than --older-than
  not-synced         Synced=False for longer than --older-than
  no-status          no provider has picked the resource up
  deleting           deletion requested, still held by finalizers
  paused             being deleted while crossplane.io/paused=true

Flags:
  --older-than D       only report problems older than D (default 15m)
  --slack-webhook URL  also post a summary to Slack (default $SLACK_WEBHOOK_URL)
  --context NAME       kubeconfig context to use (default: the current one)
  --kind K             only this kind: Subnet, subnets, or subnets.ec2.aws.upbound.io
  -n NAMESPACE         only resources in this namespace
  --problem P,...      only resources with one of these problems (create-failed, ...)
  --match GLOB         only resources whose name matches, for example 'my-app-*'
  --write-plan FILE    also write the stuck resources to a plan file you can
                       edit, then fix with '{p} fix --file FILE'
  -v, --verbose        the long output: every cause and every step. The default shows
                       one line per resource and the command to run next

It prints which cluster it is looking at first.

Examples:
  # scan the current cluster
  {p} scan

  # only the failed creates of one kind whose names start with web-
  {p} scan --kind Account --problem create-failed --match 'web-*'

  # make a plan of what to fix, review it, then fix it
  {p} scan --write-plan plan.yaml
  {p} fix --file plan.yaml

  # only things stuck for more than an hour, on another cluster
  {p} scan --older-than 1h --context my-dev-cluster

  # then fix one of the resources it listed
  {p} fix nopresources.nop.crossplane.io/orders-db -n demo

Exit codes: 0 nothing stuck, 1 stuck resources found, 2 error.
`,
	"fix": `fix: unstick one managed resource

Usage: {p} fix <kind>/<name> [-n NAMESPACE] [--apply] [--remove-finalizers]
                      [--external-name NAME] [--context NAME]
       {p} fix --file PLAN [--apply] [--remove-finalizers] [--context NAME]

Prints the recovery steps for one resource, with the exact kubectl commands.
By default it is a dry run and changes nothing. It never calls a cloud API:
steps marked [you do] (find the resource in the cloud, confirm it is gone, look
up an ID) are advice for you; steps marked [xdoc does] are carried out by --apply.
When a step needs an ID only you can find, fix says so and prints the command to
run once you have it.

Needs: get on the resource for a dry run; patch on it for --apply (annotations,
and finalizers only with --remove-finalizers). Patching usually needs a platform
admin. A dry run tells you if --apply would be refused, so you can hand the
steps, or a plan file, to someone who is allowed.

<kind> can be the kind, plural or singular, with or without the API group:
clusternopresource, ClusterNopResource, clusternopresources.nop.crossplane.io.

Flags:
  -n NAMESPACE         namespace (namespaced managed resources only)
  --apply              perform the [xdoc does] steps through the Kubernetes API
  --remove-finalizers  with --apply, also run the last-resort finalizer removal
  --external-name NAME the cloud resource's real name or ID. Needed when the cloud
                       assigns the ID (see '{p} explain <kind>'); otherwise it is
                       derived from the object
  --context NAME       kubeconfig context to use (default: the current one)
  --file PLAN          fix every resource in a plan file made by 'scan --write-plan'
  -v, --verbose        the long output: full causes, every step with its command,
                       the Git details. The default is short: what is wrong, the
                       steps in one line each, and the command to run next

Many resources at once: make a plan with '{p} scan --write-plan plan.yaml'
(add --kind, -n, --problem or --match to pick a group), edit the file, then
run 'fix --file plan.yaml'. Delete the entries you do not want to touch and
fill in externalName where it is empty. The plan only applies to the cluster it
was made for, each entry is checked again right before it is fixed, entries
that still need an externalName are skipped, and finalizers are only removed
for entries marked removeFinalizers: true when you also pass --remove-finalizers.

Examples:
  # dry run: see what it would do
  {p} fix subnets.ec2.aws.upbound.io/my-subnet

  # the cloud assigned the ID, so give it. Look it up in the cloud first.
  {p} fix subnets.ec2.aws.upbound.io/my-subnet --external-name subnet-0abc123 --apply

  # a namespaced resource
  {p} fix nopresources.nop.crossplane.io/orders-db -n demo

  # a whole plan, dry run first
  {p} fix --file plan.yaml
  {p} fix --file plan.yaml --apply

  # last resort, only after you have confirmed the cloud resource is gone
  {p} fix subnets.ec2.aws.upbound.io/my-subnet --apply --remove-finalizers

Exit codes: 0 done or nothing to do, 1 (with --file) some entries still need an externalName, 2 error.
`,
	"lint": `lint: check Compositions for external-name problems

Usage: {p} lint [--exceptions FILE] [<dir|file|->]
       {p} lint --render [--list] [--env FILE] [<dir>]
       {p} lint --clashes [--env FILE] [<dir>]
       {p} lint --diff [<dir|file|->]
       {p} lint --fix --apply [<dir|file|->]
       {p} lint --cluster [--context NAME]

Checks every composed resource of a provider the identity dataset covers. It
reports:
  - a missing external-name pin, where pinning helps
  - a pin on a kind whose ID the cloud assigns (it can never be the real ID)
  - a full ID where the kind takes a bare name, or a bare name where it needs
    a full Azure resource ID

What it cannot read: steps of function-go-templating and similar functions build
resources from templates. It lists how many it skipped, and warns about known
kinds in a template that never mention an external-name. --render covers them:
it finds the Compositions, an example XR or claim for each (matched through the
XRD), the Function documents and the EnvironmentConfigs under the directory,
renders each Composition with crossplane render (four at a time) and lints the
result. You do not name any file.

Two ways to say what to check:
  files    a directory (searched recursively), a file, or - for stdin. With no
           argument it checks the current directory. Offline: use it in Git or
           CI, before a Composition reaches a cluster. Files listed in
           .gitignore, and files that are not valid YAML (Helm templates), are
           left out with a note.
  cluster  --cluster checks the Compositions installed in the cluster, read-only.
           Needs get and list on Compositions, which are cluster-scoped, so
           usually a platform admin. Checking files needs no permissions.

Flags:
  --exclude GLOB       leave out files or directories matching GLOB, for example
                       --exclude archive (repeatable)
  --no-gitignore       also check files that .gitignore lists (by default, inside a
                       git work tree, they are left out)
  -o FORMAT            text (default), github (annotations on the pull request) or sarif
                       (for code scanning)
  --baseline FILE      ignore the findings recorded in FILE, so only new ones fail the build
  --write-baseline FILE  record the current findings in FILE and exit 0
  --diff               show a diff that pins the unpinned external-names. Only "external-name
                       is not pinned" on kinds that can be pinned is fixed, in files, never
                       in a cluster. Nothing is written
  --fix --apply        write those changes to the files (--fix alone shows the diff)
  --list               with --render: list every rendered Composition, not only the failures
  --allow-empty        exit 0 even when nothing could be checked
  --render             also render the Compositions lint cannot read (function-go-templating
                       and similar) with crossplane render, and lint the result. Needs the
                       crossplane CLI and Docker
  --env FILE           with --render: an EnvironmentConfig file to use instead of the ones found
  --clashes            implies --render. Finds composed resources that two composite kinds
                       name the same (rule name-clash); see below. Needs the crossplane CLI and Docker
  --cluster            check the installed Compositions instead of files
  --context NAME       with --cluster: kubeconfig context (default: the current one)
  --exceptions FILE    override the identity dataset for the kinds in FILE, for
                       providers the dataset does not cover

Examples:
  # the Compositions in the current directory
  {p} lint

  # a directory, leaving some out
  {p} lint compositions/ --exclude archive --exclude '*-old.yaml'

  # a directory, or one file
  {p} lint compositions/
  {p} lint compositions/webapp.yaml

  # everything under the current directory, including templated Compositions
  {p} lint --render

  # fix the unpinned names: look at the diff, then apply it
  {p} lint --diff
  {p} lint --fix --apply

  # in CI: annotations on the pull request, and only new findings fail
  {p} lint --write-baseline xdoc-baseline.json      # once, commit the file
  {p} lint -o github --baseline xdoc-baseline.json

  # accept a finding on purpose: a comment inside the resource, with a reason
  #   # xdoc:ignore unpinned -- #344, the provider writes the full ID back

  # what is installed on a cluster right now
  {p} lint --cluster --context my-dev-cluster

  # rendered output from crossplane render, read from stdin
  crossplane render xr.yaml composition.yaml functions.yaml | {p} lint -

  # in CI: a non-zero exit code fails the job
  {p} lint compositions/ || exit 1

--clashes details: two claims of different kinds can have the same name in one
namespace. If two Compositions derive the same object name for the same kind,
Crossplane refuses the second claim, because the object already belongs to the
first. If the names differ but the external-name is equal, it is worse: two
objects manage one cloud resource, and deleting one claim deletes it for both.
It renders every Composition again with one shared composite name and namespace
and compares what the Compositions of different composite kinds compose: group,
kind and object name, and for managed resources group, kind and external-name.
You get one finding per Composition and resource, naming the others. Limits:
  - a claim whose names come from a spec field, not from the composite's name,
    does not match
  - only the first render is seen; a resource that waits for the status of
    another one is missing
  - resources with generateName are skipped
  - a render that fails under the shared name is a note ("not checked"), not a finding
  - sharing on purpose can be recorded with --baseline. xdoc:ignore comments do not
    reach rendered findings

--diff and --fix details: for a resource with exactly one patch that writes metadata.name it
inserts a copy of that patch right after it, writing to the external-name
annotation. With no name patch but a literal base metadata.name it adds the
annotation to base. Several name patches, or no deterministic name, are reported
as "not fixable". Steps run by other functions (go-templating) are never edited,
you get a suggestion. The file is changed by inserting lines only: comments, key
order, blank lines and line endings stay. Each edited file is parsed again and
must differ only by the added pin, or it is not written. Running it twice
changes nothing. Exit codes: --diff 0 clean, 1 something to fix or
left over; with --fix --apply 0 nothing left, 1 findings remain, 2 error.

Exit codes: 0 no problems, 1 problems found, 2 error, a Composition that could
not be rendered, or nothing could be checked (--allow-empty exits 0 for that).
`,
	"amnesia": `amnesia: which cloud resources come back if the cluster is lost?

Usage: {p} amnesia [DIR] [--claims DIR] [--env FILE] [--exclude GLOB]
                          [--list] [-o json|github]
                          [--baseline FILE | --write-baseline FILE]

Renders every Composition as two lives of the same cluster: the files are equal,
the UID is not. Each life starts empty and is rendered again with its own
resources as live ones, until nothing new appears. What differs between the two
did not come from Git, so a rebuilt cluster won't have it. Resources that are
composed only once another one reports a cloud-assigned value (a principal ID)
are looked for in up to two more renders with made-up values. It never contacts
a cluster or a cloud.

Needs: the crossplane CLI and a running Docker, like lint --render.

Answers:
  comes back       the rebuilt cluster finds the same cloud resource
  another name     it creates a new resource next to the old one
  ID lost          the cloud assigned the ID and Git doesn't have it
  maybe lost       same, for a resource that appears only with live values; a
                   Composition may repair it itself, accept it with --write-baseline
  can get stuck    found again, but created before its external-name is known
  changes          found again, but a setting (often a password) is overwritten
  made up again    a Secret or other object with new content on every cluster
  unknown          can't be told from the files; never counted as coming back

Flags:
  --claims DIR    use your real claims or composites (a state repo) instead of the
                  examples, so the count is about what you actually run
  --env FILE      an EnvironmentConfig file to use instead of the ones found
  --exclude GLOB  leave out files or directories (repeatable)
  --list          also list the resources that come back
  -o json         the result as JSON (field paths only, never secret values)
  -o github       one annotation per answer that is not "comes back"
  --write-baseline FILE  record every answer that is not "comes back" and exit 0
  --baseline FILE ignore the answers recorded in FILE; only new ones fail. An answer is
                  Composition + resource + kind + verdict, so a resource that gets worse
                  is new, and so is a Composition that can no longer be rendered. A
                  recorded answer that is gone is mentioned, and the exit stays 0

Examples:
  {p} amnesia
  {p} amnesia . --claims ../state-alpha
  {p} amnesia --env overlays/prod/environmentconfig.yaml -o json

  # in CI: only answers that are new fail the build
  {p} amnesia --write-baseline amnesia-baseline.json      # once, commit the file
  {p} amnesia --baseline amnesia-baseline.json

Exit codes: 0 everything comes back, 1 something doesn't or is unknown, 2 error.
`,
	"import": `import: turn a Terraform state into read-only Crossplane resources

Usage: {p} import STATE|- [--type TYPE] [-n NAMESPACE | --cluster-scoped]
                          [--provider-config NAME] [--region REGION]

Writes one managed resource per Terraform resource, with managementPolicies set
to Observe: Crossplane reads the cloud resource and never changes or deletes it.
Each one gets the external-name the provider expects and the fields it needs to
find the resource. It covers the Azure, AWS and GCP providers.

It works offline: it doesn't contact a cloud, a cluster or Terraform, and it
doesn't apply anything. A state holds secrets. Only IDs, names and other
identifying fields are written, and values marked sensitive are left out.

STATE is the output of 'terraform show -json' or a terraform.tfstate file.
The manifests go to stdout and the summary to stderr. A resource that
needs your attention has a line that starts with '# CHECK:'.

Flags:
  --type TYPE             only this Terraform type (repeatable)
  -n NAMESPACE            namespace for the resources (default "default")
  --cluster-scoped        write the cluster-scoped kinds of Crossplane v1
  --provider-config NAME  provider config to use (a ClusterProviderConfig, or a
                          ProviderConfig with --cluster-scoped)
  --region REGION         AWS region for resources whose state doesn't name one

Examples:
  terraform show -json | {p} import - > observe.yaml
  {p} import terraform.tfstate --type aws_vpc --type aws_subnet
  {p} import state.json -n platform --provider-config prod

Crossplane doesn't take over the resources until you change
managementPolicies. Compare spec.forProvider with the real resource before
you do: Crossplane changes the resource to match the spec.

Exit codes: 0 everything written, 1 something to check or not written, 2 error.
`,
	"explain": `explain: how does a kind's external-name work?

Usage: {p} explain <Kind|group/Kind|terraform_type> [-o json]

Prints what the identity dataset knows about a kind: how its external-name is
derived, whether you can pin it, the ID template, known upstream issues, and
one line of advice. Offline, no cluster needed. The argument is matched
case-insensitively against kinds and Terraform types of the Azure, AWS and GCP
providers. If a bare kind exists in several providers it lists them and exits 1;
use group/Kind to pick one.

Flags:
  -o json    print the raw record instead of text

Examples:
  {p} explain LinuxWebApp
  {p} explain azurerm_storage_account
  {p} explain ec2.aws.upbound.io/Subnet
  {p} explain Subnet -o json

Exit codes: 0 found, 1 ambiguous, 2 not found or error.
`,
	"upgrade": `upgrade: which kinds change in a newer provider release?

Usage: {p} upgrade [DIR|FILE] [--exclude GLOB] [-o json]

Compares every Azure, AWS and GCP managed resource kind in the files with the
provider releases in the identity dataset (it prints which ones). It works
offline and also reads the resources inside go-templates.

Answers:
  gone              the kind does not exist in that release
  API version gone  the kind exists, but not with this apiVersion
  newer version     it still exists; the newer version can have other fields

It compares kinds and API versions only, not fields, defaults or behaviour.

Flags:
  --exclude GLOB  leave out files or directories (repeatable)
  -o json         the result as JSON

Examples:
  {p} upgrade
  {p} upgrade compositions/ -o json

Exit codes: 0 nothing is gone, 1 a kind or API version is gone, 2 error.
`,
	"known": `known: look up an error message

Usage: {p} known [TEXT|-]

Searches a list of failures of Crossplane, its Azure provider and Argo CD that
were met on real clusters. Each one has the cause, the fix, and what it is based
on. Without TEXT it lists them all; - reads the text from stdin. Offline.

Examples:
  {p} known 'cannot determine creation result'
  kubectl describe subnet.network.azure.upbound.io/my-subnet | {p} known -

Exit codes: 0 found, 1 no match, 2 error.
`,
	"mcp": `mcp: answer questions from an AI assistant

Usage: {p} mcp [--dir DIR] [--context NAME]

An MCP server on stdin and stdout, for Claude Code, Claude Desktop, Cursor, VS
Code and other clients. The client starts it; you don't run it yourself.

Tools: check_compositions, rebuild_test, find_stuck_resources,
explain_stuck_resource, import_terraform_state, check_provider_upgrade and
find_known_failure. They run the commands of this program and change nothing:
there is no tool for 'fix --apply'.

What the assistant can see:
  files    only what is under --dir (default: the directory it is started in)
  cluster  what your kubeconfig user can read, in the context you choose here;
           the assistant cannot pick another one
The answers go to the assistant, and so to its provider. They can hold resource
names, cloud IDs and error messages. Values that a Terraform state marks as
sensitive, and generated passwords, are left out.

rebuild_test, and check_compositions with render, start the function images your
files name in Docker, like 'crossplane render' does. Use them on files you trust.

Flags:
  --dir DIR       the only directory the tools may read
  --context NAME  kubeconfig context to use (default: the current one)

Examples:
  # Claude Code, in the repository with your Compositions
  claude mcp add crossplane-doctor -- {p} mcp

  # another directory and a fixed cluster
  claude mcp add crossplane-doctor -- {p} mcp --dir ~/platform --context dev
`,
	"hashid": `hashid: compute a cloud ID that Terraform derives by hashing

Usage: {p} hashid nacl-rule --nacl ID --rule N --egress=true|false --protocol P

Some AWS IDs are not assigned by AWS: the Terraform provider computes them from
the resource's attributes. If Crossplane loses such an ID, you can recompute
it offline. Today: nacl-rule, the network ACL rule ID ('nacl-...').

Flags:
  --nacl ID        the network ACL's ID (acl-...)
  --rule N         the rule number
  --egress=BOOL    true for an egress rule, false for ingress
  --protocol P     the protocol exactly as configured in the resource
                   (for example -1, tcp, 6): the string matters

Example:
  {p} hashid nacl-rule --nacl acl-0fe2a88c9076d3be6 --rule 100 --egress=false --protocol=-1
  nacl-989123708

  # then point Crossplane at it
  kubectl annotate networkaclrule.ec2.aws.upbound.io/my-rule \
    crossplane.io/external-name=nacl-989123708 --overwrite
`,
	"version": `version: print the version

Usage: {p} version
       {p} --version
`,
}

// helpFor returns the full help for a command, or false if unknown.
func helpFor(cmd string) (string, bool) {
	s, ok := helpTexts[cmd]
	return render(s), ok
}

func wantsHelp(args []string) bool {
	for _, a := range args {
		if a == "-h" || a == "--help" || a == "-help" {
			return true
		}
	}
	return false
}

// badUsage prints what is wrong and the command's Usage lines to stderr, not
// the whole overview, and returns the exit code 2.
func badUsage(cmd, msg string) int {
	fmt.Fprintf(os.Stderr, "error: %s\n\n", msg)
	if h, ok := helpFor(cmd); ok {
		if _, rest, found := strings.Cut(h, "Usage:"); found {
			block, _, _ := strings.Cut(rest, "\n\n")
			fmt.Fprintf(os.Stderr, "Usage:%s\n\n", block)
		}
	}
	fmt.Fprintf(os.Stderr, "Run '%s help %s' for the flags and examples.\n", progName(), cmd)
	return 2
}

func errOr(err error, def string) string {
	if err != nil {
		return err.Error()
	}
	return def
}
