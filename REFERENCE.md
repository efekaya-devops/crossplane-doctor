# crossplane-doctor reference

The full explanation: every command with its flags and output, the recovery steps, GitOps, permissions and the identity data. For the short version see the [README](README.md).

## The causes in detail

Sooner or later a managed resource hangs. `kubectl get managed` shows it `READY False` for hours, or you deleted it and it never goes away. The usual causes:

- **A lost create result.** Before a provider calls the cloud API to create something, Crossplane writes the annotation `crossplane.io/external-create-pending`. Afterwards it writes `external-create-succeeded` or `external-create-failed`. If the result never gets recorded (the provider restarted, the write failed), Crossplane can't tell whether the cloud resource exists. To avoid creating a duplicate it stops reconciling that resource, deletes included, with the message `cannot determine creation result - remove the crossplane.io/external-create-pending annotation if it is safe to proceed`.
- **A lost external-name.** Some cloud resources take a while to create. If the provider can't read the new resource back in time, `crossplane.io/external-name` stays empty. On the next reconcile the provider can't find the resource, tries to create it again, the cloud API says it already exists, and the resource carries `external-create-failed` from then on. It never becomes Ready and can't be deleted cleanly.
- **A delete the provider can't finish.** The cloud API refuses (something still depends on the resource), credentials are gone, or reconciliation is paused. The object keeps its finalizer and stays in `Terminating`.

Fixing these by hand means reading annotations, checking the cloud console, editing annotations and, as a last resort, removing finalizers. Getting that last step wrong leaves an orphaned cloud resource that nobody manages and that keeps costing money.

The structural fix for the second case is to set `crossplane.io/external-name` in the Composition from the same field that sets the name, so it never depends on the provider reading it back. That works for most kinds, but not all: some kinds use a full resource ID as external-name (the Azure `LinuxFunctionApp` and `LinuxWebAppSlot` kinds, for example), and a bare-name pin breaks them; some kinds take a name the cloud assigns, and any pin is wrong. `crossplane-doctor lint` knows the difference: it carries an identity dataset for the upjet providers (see [Identity data](#identity-data)).

### Lint in CI

The snippets call the `crossplane-doctor` binary that `go install` puts on the path. If you link it as `xdoc` (see the README), the commands are the same.

Every variant starts the same way. Check out the repo, install Go, and install the tool:

```yaml
name: crossplane lint
on: pull_request

jobs:
  lint:
    runs-on: ubuntu-latest
    permissions:
      contents: read
    steps:
      - uses: actions/checkout@v4
      - uses: actions/setup-go@v5
        with:
          go-version: '1.22'
      - run: go install github.com/efekaya-devops/crossplane-doctor@latest
      - run: echo "$(go env GOPATH)/bin" >> "$GITHUB_PATH"
      - run: crossplane-doctor lint -o github --baseline xdoc-baseline.json .
```

`-o github` shows each finding as an annotation on the pull request line. Before you add this job, record the findings that already exist and commit the file once:

```sh
crossplane-doctor lint --write-baseline xdoc-baseline.json .
git add xdoc-baseline.json
git commit -m "Add lint baseline"
```

`--baseline` ignores the findings in that file, so only new findings fail the build. Findings match the baseline by path relative to the baseline's own directory, so lint can run from any directory as long as `--baseline` points at the file.

Exit codes: 0 clean, 1 findings, 2 error, nothing checked, a Composition that could not be rendered, or a Composition file that is not valid YAML (skipped Helm templates are fine). Every skipped file is listed.

**SARIF for code scanning.** Add `security-events: write` to the job permissions, then replace the last `run` step with these. The lint step writes the report even when it finds problems, so the upload step runs with `if: always()`. Code scanning on a private repo needs GitHub Advanced Security.

```yaml
      - run: crossplane-doctor lint -o sarif . > xdoc.sarif
      - uses: github/codeql-action/upload-sarif@v3
        if: always()
        with:
          sarif_file: xdoc.sarif
```

Add `--baseline xdoc-baseline.json` to the lint command if you want the baseline to apply here too.

**Rendered Compositions (`lint --render`).** This needs Docker and the `crossplane` CLI. Docker is on `ubuntu-latest`. The CLI is not, so install it in a step before the lint:

```yaml
      - name: Install crossplane CLI
        run: |
          curl -sL "https://raw.githubusercontent.com/crossplane/crossplane/main/install.sh" | sh
          sudo mv crossplane /usr/local/bin/
      - run: crossplane-doctor lint --render .
```

The install script comes from the `main` branch, so the CLI version is not pinned. Render pulls Function images from a registry, so the runner needs network access to it. A failed render exits 2 and the report names the step that failed.

## Commands

Every command has built-in help with a description, its flags and examples: `crossplane-doctor help <command>` (or `<command> --help`). With no arguments you get the overview.

```sh
crossplane-doctor help fix
```

Exit codes for all commands: 0 nothing found, 1 findings (and an ambiguous `explain` match), 2 error.

### lint

```sh
crossplane-doctor lint [--exclude GLOB] [--no-gitignore] [--render [--env FILE]] [<dir|file|->]
crossplane-doctor lint --clashes [--env FILE] [<dir>]
crossplane-doctor lint --cluster [--context NAME]
```

Two ways to say what to check. With files, it reads every `.yaml`/`.yml` file under the path (or stdin with `-`); with no path it checks the current directory. That is offline, for Git and CI, before a Composition reaches a cluster. Inside a git work tree, files that `.gitignore` lists are left out (`--no-gitignore` includes them), `--exclude GLOB` leaves out more (repeatable, matched against the path and each of its parts, for example `--exclude archive`), and files that are not valid YAML, such as Helm templates, are skipped with a note. With `--cluster` it reads the Compositions installed in the cluster instead (read-only) and prints which cluster it is looking at. It checks:

- Compositions in pipeline mode, for each step that uses function-patch-and-transform (input kind `Resources`), including patch sets;
- Compositions in the older Resources mode;
- rendered managed resources, so you can pipe in `crossplane render` output.

For each composed resource in the [identity dataset](#identity-data) it reports a missing external-name pin, a pin that can never be the real ID, or a full ID where the kind takes a bare name. Example from the test fixtures in this repo:

```text
$ crossplane-doctor lint testdata/
note: pipeline steps using other functions were not checked: function-go-templating (1)
testdata/bad/compositions.yaml: Composition webapp step "resources" resource "storage" (Account): crossplane.io/external-name is not pinned; a create that is slow to report back can leave it empty, the next reconcile creates again and the resource wedges with external-create-failed. Patch it from the same field that sets the name. (external-name is name)
testdata/bad/compositions.yaml: Composition webapp step "resources" resource "app" (LinuxFunctionApp): external-name is pinned to a plain field copy but this kind needs a full ID starting with "/subscriptions/" (the cloud assigns the ID; if the provider loses it the resource wedges and must be looked up in the cloud). Build the ID with CombineFromComposite, or drop the pin.
testdata/bad/compositions.yaml: Composition webapp step "resources" resource "subnet" (Subnet): external-name of Subnet is assigned by the cloud (IdentifierFromProvider); a pinned value is never the real ID. Remove the pin.
testdata/bad/compositions.yaml: Composition webapp step "resources" resource "webapp" (LinuxWebApp): this kind takes the bare name as external-name; the provider builds the full ID from template /subscriptions/{subscriptionId}/resourceGroups/{resource_group_name}/providers/Microsoft.Web/sites/{name}. Pin the bare value.
testdata/bad/compositions.yaml: Composition legacy-network resource "vnet" (VirtualNetwork): crossplane.io/external-name is not pinned; ...

7 external-name problem(s) found
```

A pin that passes looks like this:

```yaml
patches:
  - fromFieldPath: metadata.name
    toFieldPath: metadata.annotations[crossplane.io/external-name]
    transforms:
      - type: string
        string: { type: Format, fmt: "rg-%s" }
```

and for an ID-format kind:

```yaml
patches:
  - type: CombineFromComposite
    combine:
      variables:
        - fromFieldPath: spec.subscriptionId
        - fromFieldPath: spec.resourceGroup
        - fromFieldPath: metadata.name
      strategy: string
      string:
        fmt: "/subscriptions/%s/resourceGroups/%s/providers/Microsoft.Web/sites/%s"
    toFieldPath: metadata.annotations[crossplane.io/external-name]
```

### Name clashes: `--clashes`

Two claims of different kinds can have the same name in one namespace. If two Compositions derive the same object name for the same composed kind, Crossplane refuses the second claim, because the object already belongs to the first. If the object names differ but the external-name is equal, it is worse: two objects manage one cloud resource, and deleting one claim deletes it for both.

`--clashes` implies `--render`. It renders every Composition again with one shared composite name (`xdocclash`) and one shared namespace (the one most examples already use, so that lookups in it still work). Then it compares what Compositions of different composite kinds compose:

- group, kind and object name, for all composed objects;
- group, kind and external-name, for managed resources.

Two Compositions of the same composite kind cannot clash, so they are not compared. You get one finding per Composition and resource (rule `name-clash`), naming the others.

Limits:

- A claim whose names come from a spec field, not from the composite's name, does not match.
- It sees only the first render. A resource that waits for the status of another one is missing.
- Resources with `generateName` are skipped.
- A render that fails under the shared name is not a finding. It is listed in the notes as not checked.
- Plain external-names such as `snet` can match across unrelated parents. Check the finding before you rename.
- If the sharing is on purpose, record it with `--write-baseline` and `--baseline`. A `# xdoc:ignore name-clash` comment does not reach rendered findings, because they have no place in the file.

Without `--clashes`, `lint` behaves as before.

### Fixing what lint finds: `--diff` and `--fix --apply`

```sh
crossplane-doctor lint --diff           # a diff of what it would change, nothing is written
crossplane-doctor lint --fix --apply    # apply it
```

It fixes one finding only: "external-name is not pinned" on kinds that can be pinned (`explain <Kind>` says `pinnable: yes`). It never adds a pin to a kind whose ID the cloud assigns, never touches a live cluster (`--diff` and `--fix` with `--cluster` are refused) and never edits a template.

- A resource with exactly one patch that writes `metadata.name` gets a copy of that patch, directly after it, writing to `metadata.annotations[crossplane.io/external-name]`. Type, source, transforms and policy are identical.
- A resource with no name patch but a literal `base.metadata.name` gets the same literal as the external-name annotation in `base`.
- Several name patches, or no deterministic name, are reported as "not fixable" with the reason.
- Steps run by other functions (`function-go-templating`) are not edited. You get a suggestion with the file, step and the annotation to add.

Files are changed by inserting lines only, so comments, key order, blank lines, flow-style transforms, other documents in the file and CRLF line endings stay as they were. After writing, each edited file is parsed again and must differ only by the added pin; if not, it is not written. A second `--fix --apply` changes nothing. Exit codes: `--diff` 0 if clean, 1 if there is something to fix or left over; with `--fix --apply` 0 if nothing is left, 1 if findings remain, 2 on error.

```text
$ crossplane-doctor lint --diff
webappplatform/composition.yaml:302 webappplatforms.platform.example.org/create-resources/web-app (LinuxWebApp): added external-name pin from FromCompositeFieldPath patch from metadata.name

--- a/webappplatform/composition.yaml
+++ b/webappplatform/composition.yaml
@@ -344,6 +344,9 @@
               - fromFieldPath: metadata.name
                 toFieldPath: metadata.name
                 transforms: [{ type: string, string: { type: Format, fmt: "app-%s" } }]
+              - fromFieldPath: metadata.name
+                toFieldPath: metadata.annotations[crossplane.io/external-name]
+                transforms: [{ type: string, string: { type: Format, fmt: "app-%s" } }]
               - fromFieldPath: spec.location

1 fixable, 0 not fixable, 0 suggestions
```

### Accepting a finding on purpose

A comment inside the composed resource (or in the comment lines right above it) with the rule and a reason hides that finding:

```yaml
          - name: app
            # xdoc:ignore unpinned -- #344, the provider writes the full ID back
            base:
              ...
```

A comment without `-- <reason>` does not count, and the report says so. The rule names are the ones in the report: `unpinned`, `pinned-cloud-id`, `id-format`.

What `lint` cannot read: steps of `function-go-templating` and similar functions build resources from templates. The report counts the steps it skipped and warns, as "possible problems", about known kinds in a template that never mention an external-name annotation (the template is not analysed, so check those by hand). Functions that create no resources, such as `function-environment-configs`, are not counted. To cover templated resources, let lint render them for you:

```sh
crossplane-doctor lint --render
```

It needs the `crossplane` CLI and Docker, and no file names. It finds, under the directory, the Compositions lint cannot read, an example XR or claim for each (matched through the XRD), the `Function` documents and the `EnvironmentConfig`s, runs `crossplane render` for each Composition (four at a time) and lints the result. Every example is paired with its Composition through `compositionRef` or `compositionSelector` (an example that names none is rendered with each Composition of its kind), all other resources found are passed in as required resources so lookups and guards work, Docker is checked first, and a failed render does not stop the others. The report ends with one line, such as `34 rendered, 4 failed`, and lists what did not render (`--list` lists all). A failed render, or nothing to check, exits 2 (`--allow-empty` exits 0 for the latter). If several examples or EnvironmentConfigs match, the first is used and the report says so; `--env FILE` picks the EnvironmentConfig file. You can still do it by hand for one Composition:

```sh
crossplane render xr.yaml composition.yaml functions.yaml | crossplane-doctor lint -
```

The report is grouped by file, one block per problem with the finding, why it matters and what to do:

```text
base/apis/webapp/composition.yaml
  ✗ webapps.platform.example.org › create-resources › web-app (LinuxWebApp)
      external-name is not pinned
      why a create that is slow to report back can leave it empty; the next reconcile creates
          again and the resource wedges with external-create-failed
      fix Patch crossplane.io/external-name from the same field that sets the name (external-name is name).

✗ 1 problem(s) in 1 file(s); 83 composed resource(s) checked.
```

### scan

```sh
crossplane-doctor scan [--older-than 15m] [--slack-webhook URL]
```

Read-only. Lists every CRD in the `managed` category (the same set `kubectl get managed` shows), lists their objects in all namespaces and reports:

| Problem | When |
|---|---|
| `create-failed` | `external-create-failed` is set, no `external-create-succeeded` after it, and the resource isn't Ready |
| `create-pending` | `external-create-pending` is set with no result after it, for longer than `--older-than` |
| `name-not-recorded` | `external-create-succeeded` is set, `external-name` is empty and Ready has been False for longer than `--older-than`: the provider reported the create as done but never recorded the name |
| `not-ready` / `not-synced` | the Ready or Synced condition has been False for longer than `--older-than` |
| `no-status` | no conditions at all after `--older-than`: no provider has picked it up |
| `deleting` | deletion was requested longer than `--older-than` ago |
| `paused` | it is being deleted while `crossplane.io/paused=true` |

Steps for `name-not-recorded`: look the cloud resource up (lookup hint), then `fix <kind>/<name> --external-name <ID> --apply`, which sets external-name, removes `external-create-pending` if present and adds `crossplane-doctor/unwedged-at`. For kinds whose external-name can be derived (not provider-generated in the dataset) that step is `[xdoc does]` without an ID. The last step is yours: if nothing changes within a few minutes, restart the provider pod, because the provider keeps state that annotations do not clear. Seen live on an Azure `LinuxFunctionApp` (provider v2.5.6): the app exists, both create annotations carry the same timestamp, Ready stays False `Creating`; there the provider could not observe the app even after the name was set, so `xdoc` can unwedge the object but not make that kind observable.

`create-failed` has no age check, because every failed retry writes a new timestamp. A Ready resource that still carries an old `external-create-failed` annotation is not reported; providers never remove it.

The default output is one line per resource. `-v` gives the long form below. Output captured on a k3d cluster with Crossplane 2.5 and provider-nop, where one resource was locked with a pending annotation and then deleted, and another carries `external-create-failed`:

```text
$ crossplane-doctor scan --older-than 1m -v
clusternopresources.nop.crossplane.io/app-storage
  create-pending  a create started at 2026-12-14T18:38:21Z never recorded a result. Crossplane will not reconcile or delete this resource until the pending annotation is removed.
  not-ready       Ready=False for 1m: Creating
  not-synced      Synced=False for 1m: ReconcileError: cannot determine creation result - remove the crossplane.io/external-create-pending annotation if it is safe to proceed
  deleting        deletion requested 1m ago, still held by finalizers [finalizer.managedresource.crossplane.io]
  recovery (run `crossplane-doctor fix clusternopresources.nop.crossplane.io/app-storage` for the commands):
    check        Find the cloud resource in the provider's console or CLI
    check        If a composition or GitOps tool sets external-name on this object, make sure it sets the same value, or it will undo the next step
    apply        Point Crossplane at the existing resource, remove the create lock and trigger a reconcile
    check        Watch it reconcile
    last-resort  Only after you have confirmed the cloud resource is gone: remove the finalizers so Kubernetes can drop the object

nopresources.nop.crossplane.io/orders-db -n demo
  create-failed   the last external create failed (2026-12-14T18:38:21Z) and none succeeded after it. If the error says the resource already exists, it was created but its external-name was never recorded.
  not-ready       Ready=False for 5m: (no reason given)
  recovery (run `crossplane-doctor fix nopresources.nop.crossplane.io/orders-db -n demo` for the commands):
    check        Find the cloud resource in the provider's console or CLI
    check        If a composition or GitOps tool sets external-name on this object, make sure it sets the same value, or it will undo the next step
    apply        Point Crossplane at the existing resource, remove the create lock and trigger a reconcile
    check        Watch it reconcile

2 managed resource type(s) checked, 2 stuck resource(s) found
```

### fix

```sh
crossplane-doctor fix <kind>/<name> [-n NAMESPACE] [--apply] [--remove-finalizers] [--external-name NAME]
```

`<kind>` can be the kind, plural or singular, with or without the API group (`clusternopresource`, `ClusterNopResource`, `clusternopresources.nop.crossplane.io`). Without `--apply` it changes nothing and prints the steps with the exact kubectl commands:

```text
$ crossplane-doctor fix clusternopresource/app-storage -v
clusternopresources.nop.crossplane.io/app-storage (cluster https://0.0.0.0:49965)
  create-pending  a create started at 2026-12-14T18:38:21Z never recorded a result. Crossplane will not reconcile or delete this resource until the pending annotation is removed.
  ...
Steps:
1. [you do] Find the cloud resource in the provider's console or CLI. If it exists, external-name must be its name (or ID). If it does not exist, removing the lock lets the provider carry on: create it again, or finish a pending delete.
2. [you do] If a composition or GitOps tool sets external-name on this object, make sure it sets the same value, or it will undo the next step.
3. [xdoc does] Point Crossplane at the existing resource, remove the create lock and trigger a reconcile.
     kubectl annotate clusternopresources.nop.crossplane.io/app-storage crossplane.io/external-name=app-storage crossplane.io/external-create-failed- crossplane.io/external-create-pending- crossplane-doctor/unwedged-at=2026-12-14T18:39:50Z --overwrite
4. [you do] Watch it reconcile. If nothing changes within a few minutes, restart the provider pod.
     kubectl get clusternopresources.nop.crossplane.io/app-storage -w
5. [xdoc does, only with --remove-finalizers] Only after you have confirmed the cloud resource is gone: remove the finalizers so Kubernetes can drop the object. If the cloud resource still exists it becomes orphaned: nothing manages or deletes it any more and it keeps costing money.
     kubectl patch clusternopresources.nop.crossplane.io/app-storage --type=merge -p '{"metadata":{"finalizers":[]}}'

Dry run: nothing changed. --apply performs the [xdoc does] steps; add --remove-finalizers for the [xdoc does, only with --remove-finalizers] one.
```

With `--apply` it performs the `[xdoc does]` steps through the Kubernetes API, the same patches as the printed commands:

```text
$ crossplane-doctor fix clusternopresource/app-storage --apply --remove-finalizers
...
done: kubectl annotate clusternopresources.nop.crossplane.io/app-storage crossplane.io/external-name=app-storage crossplane.io/external-create-failed- crossplane.io/external-create-pending- crossplane-doctor/unwedged-at=2026-12-14T18:39:50Z --overwrite
skipped: the provider can act again now; give it a few minutes to delete the resource itself, then re-run if it is still stuck
```

A few seconds later the provider had deleted the resource and removed its own finalizer. The finalizer step was held back on purpose: it only runs when you pass `--remove-finalizers` and the same run didn't just unlock the resource.

`fix` never calls a cloud API. The `[you do]` steps are yours, and `[you, then xdoc]` is a step xdoc does once you give it a value: find the cloud resource, look up an ID. When a step needs an ID only you can find (a kind where the cloud assigns it), `fix` does nothing for it and prints the command to run once you have the ID: `kubectl xdoc fix <kind>/<name> --external-name '<the ID>' --apply`; it exits 1 so scripts notice.

An Azure ID given to `--external-name` (one that starts with `/subscriptions/`) gets the case of its keyword segments fixed first. `az` returns `resourcegroups` in lower case, which the provider's ID parser rejects; `fix` changes `subscriptions`, `resourceGroups` and `providers` to the spelling the provider needs, only at their standard positions and never in a name, and prints `note: changed 'resourcegroups' to 'resourceGroups' in the ID`. Other IDs are used as given.

`--external-name` also corrects a wrong value after the create locks are gone. When you pass it, the resource is not Ready or not Synced and the annotation differs, `fix` offers the `[xdoc does]` step "Set external-name to the given value and trigger a reconcile" (it sets the annotation and adds `crossplane-doctor/unwedged-at`; there are no locks to remove). It never applies to a resource that is Ready and Synced, and without `--external-name` nothing changes. Plan files (`--file`) don't get this step.

### Fixing many resources at once: plan files

`scan` can write the stuck resources to a plan file, which you edit and then hand to `fix`:

```sh
crossplane-doctor scan --write-plan plan.yaml     # all stuck resources, or narrow them down:
crossplane-doctor scan --kind Account --problem create-failed --match 'web-*' --write-plan plan.yaml
$EDITOR plan.yaml                                 # delete entries, fill in externalName where it is empty
crossplane-doctor fix --file plan.yaml            # dry run: every step, nothing changes
crossplane-doctor fix --file plan.yaml --apply
```

Filters for `scan`: `--kind` (`Subnet`, `subnets` or `subnets.ec2.aws.upbound.io`), `-n NAMESPACE`, `--problem create-failed,create-pending,...` and `--match 'glob*'`.

```yaml
cluster:
  context: my-dev-cluster
  server: https://example:6443
resources:
  - resource: accounts.storage.azure.upbound.io/acc1
    problems: [create-failed, not-ready]
    externalName: stacc1
    removeFinalizers: false
  # TODO: fill in externalName. Look it up: aws ec2 describe-subnets ...
  - resource: subnets.ec2.aws.upbound.io/my-subnet
    problems: [create-pending]
    externalName: ""
    removeFinalizers: false
```

Safety rules: the plan only applies to the cluster it was made for (`fix --file` refuses on any other); each entry is checked again right before it is fixed and skipped if it is no longer stuck; an entry that needs an `externalName` (the cloud assigns the ID) and has none is skipped, never guessed; finalizers are only removed for entries with `removeFinalizers: true` when you also pass `--remove-finalizers`. Exit code 1 means some entries still need an `externalName`; 2 means a failure.

### explain

```sh
crossplane-doctor explain <Kind|group/Kind|terraform_type> [-o json]
```

Prints everything the identity dataset knows about a kind (how its external-name is derived, whether pinning it helps, known upstream issues) and ends with one advice line. Offline, no cluster needed. The argument is matched case-insensitively against kinds and Terraform types in all three providers; `group/Kind` restricts it to one provider. `-o json` prints the raw record.

```text
$ crossplane-doctor explain LinuxWebApp
LinuxWebApp (web.azure.upbound.io, web.azure.m.upbound.io) = azurerm_linux_web_app, provider-upjet-azure v3.0.0
identity:        templated
external-name:   name
ID template:     /subscriptions/{subscriptionId}/resourceGroups/{resource_group_name}/providers/Microsoft.Web/sites/{name}
pinnable:        yes
wedge risk:      low
known issues:    https://github.com/crossplane-contrib/provider-upjet-azure/issues/1202 (closed)
upstream rule:   TemplatedStringAsIdentifier("name", ...)

Pin it in the composition from the same field that sets the name.
```

A bare `Kind` can exist in more than one provider (try `explain Cluster`); then it lists the matches as `group/Kind (terraformType)` and exits 1.

### amnesia

```sh
crossplane-doctor amnesia [DIR] [--claims DIR] [--env FILE] [--exclude GLOB] [--list] [-o json|github] [--baseline FILE | --write-baseline FILE]
```

The question: the cluster is gone and all you have is Git. Which cloud resources does a new cluster find again?

`lint` checks that a name is pinned. `amnesia` checks that the name is still the same on the next cluster. It renders every Composition as two lives of the same cluster, with equal files and a different UID. Each life starts empty and is rendered again with its own resources fed back as live ones, until nothing new appears. What differs between the lives did not come from Git.

Some resources are composed only once another resource reports a value the cloud assigns, such as the principal ID of an identity, so the renders above never contain them. For Compositions that read such values, amnesia renders at most two more rounds with made-up values: every composed resource is live and has the `status.atProvider` fields the Composition reads, and the composite status has the fields it reads that no render wrote. Resources that only appear then are judged with the same rules and marked `onlyWithLiveValues` in JSON. Answers for the other resources do not change. A name built from a made-up value is `unknown`, never `returns`.

| Answer | JSON `verdict` | Meaning |
|---|---|---|
| Comes back | `returns` | same identity in both lives |
| Comes back, but can get stuck first | `late` | created before its external-name is known, because that needs another live resource |
| Comes back, but changes | `changes` | found again, but a setting is not in Git, so the cluster tries to overwrite the live one |
| Gets another name | `renamed` | a new resource next to the old one, also when a parent in its ID is renamed |
| ID lost | `lost` | the cloud assigned the ID. Creating it again gives a duplicate or an "already exists" error; the dataset doesn't say which |
| Appears only later, ID probably lost | `maybe-lost` | composed only once another resource reports a value, and the cloud assigns its ID. A Composition can repair this itself by taking the existing ID from the "already exists" error; the files don't show that. If yours does, accept the answer with `--write-baseline` |
| Made up again | `regenerated` | not a cloud resource, but new content on every cluster, such as a random password in a Secret |
| Unknown | `unknown` | can't be told from the files. Never counted as coming back |

Secret values are never printed, only the path of the field.

What it does not know:

- Whether a rebuild really works. It is a prediction from the files, not a restore test.
- Data inside databases, disks and buckets, and cloud resources Crossplane doesn't manage.
- Values only the cloud makes, such as a principal ID or a hostname. Live resources get a made-up ID, their own settings as status and a made-up value for each status field the Composition reads. A resource that needs a real value (a condition on it, a field the Composition reads in another way than the scan finds) or more than two extra rounds is missing from the result.
- Parents chosen with a selector (`fooSelector`). Only `fooRef` and plain values are followed.
- Resources inside a nested composite.

Exit codes: 0 everything comes back, 1 something doesn't, is unknown or could not be rendered, 2 error.

For CI, `--write-baseline FILE` records every answer that is not "comes back" and exits 0. Later, `--baseline FILE` fails (exit 1) only on answers that are not recorded. An answer is Composition, composed resource name, kind and verdict. It does not use line numbers, the path of the example or anything that differs per run. A resource that gets worse or changes verdict is new, and so is a Composition that can no longer be rendered. When a recorded answer is gone, one line says so and the baseline can be shortened; the exit stays 0. `-o github` prints one annotation per answer that is not "comes back".

### import

```sh
crossplane-doctor import STATE|- [--type TYPE] [-n NAMESPACE | --cluster-scoped] [--provider-config NAME] [--region REGION]
```

Turns a Terraform state into managed resources that only observe. `STATE` is the output of `terraform show -json` or a `terraform.tfstate` file (version 4); `-` reads stdin. The manifests go to stdout, the summary to stderr.

```yaml
# module.net.azurerm_subnet.this["app"]
apiVersion: network.azure.m.upbound.io/v1beta2
kind: Subnet
metadata:
  name: net-this-app
  namespace: default
  annotations:
    crossplane.io/external-name: app
spec:
  managementPolicies:
    - Observe
  forProvider:
    resourceGroupName: rg-shop
    virtualNetworkName: vnet
```

The hard part of an import is the external-name: for one kind it is the name, for another the full cloud ID, for a third a part of it. `import` reads it from the state the way the provider does. For 2,256 of the 2,302 Terraform types in the dataset that rule gives the same result as the provider's own code; one more could not be compared, and 45 have no rule, so those are listed as not written.

A line that starts with `# CHECK:` marks what the state did not settle:

- a field that identifies the resource is missing, for example because the state was written by an older Terraform provider
- the ID has another shape than the provider expects
- the provider reads a name back differently than it is

What it does not do:

- **Settings.** Only the fields that identify a resource are written. Other values, secrets among them, never leave the state. Before you change `managementPolicies` to `["*"]`, copy the settings you want to keep from `status.atProvider` to `spec.forProvider`: Crossplane changes the resource to match the spec.
- **Terraform.** The state stays as it is. Remove a resource from Terraform (`terraform state rm`, or a `removed` block) before Crossplane manages it, or the two will undo each other's changes.
- **Older providers.** The manifests use the newest API version of the providers named in the summary. An older provider can have other versions and fields.
- **Compositions.** You get loose managed resources, not claims or composites.

Tested on a live Azure subscription: a resource group, a lock, a role assignment and two identities from a real Terraform state became Ready and Synced, and kept their external-name. AWS and GCP are checked against the provider code and, for a few AWS kinds, against the CRD schemas, not in a live account.

Exit codes: 0 everything written, 1 something to check or not written, 2 error.

### upgrade

```sh
crossplane-doctor upgrade [DIR|FILE] [--exclude GLOB] [-o json]
```

Compares each Azure, AWS and GCP managed resource kind in the files with the provider releases in the [identity data](#identity-data). It reads lines, not YAML, so it also sees the resources inside go-templates.

| Answer | JSON `status` | Meaning |
|---|---|---|
| Gone | `gone` | that release has no such kind; if another API group has a kind with that name, it is mentioned |
| API version gone | `version-gone` | the kind exists, but not with this `apiVersion` |
| A newer version exists | `newer` | nothing breaks because of this alone; the newer version can have other fields |

What it does not do:

- **Fields.** A renamed or removed field, another default or other behaviour is not reported. Read the release notes and render your Compositions against the new release.
- **Other releases.** It knows one release per provider, the ones it prints on the first line.
- **Templated kinds.** An `apiVersion` or `kind` that is itself a template expression is counted, not checked.

Exit codes: 0 nothing is gone, 1 a kind or API version is gone, 2 error.

### known

```sh
crossplane-doctor known [TEXT|-]
```

Looks up an error message in [`known/failures.json`](known/failures.json): failures met on real clusters, with the cause, the fix and what that is based on, including what was not tested. `scan -v` names the entry when the `Ready` or `Synced` message of a stuck resource matches one. Without text it lists all entries.

Exit codes: 0 found, 1 no match, 2 error.

### mcp

```sh
crossplane-doctor mcp [--dir DIR] [--context NAME]
```

An [MCP](https://modelcontextprotocol.io) server on stdin and stdout. The AI client starts it.

| Tool | Runs | Needs |
|---|---|---|
| `check_compositions` | `lint`, with `render` also `lint --render` | files; Docker and the crossplane CLI for `render` |
| `rebuild_test` | `amnesia` | files, Docker, the crossplane CLI |
| `find_stuck_resources` | `scan -v` | a kubeconfig that may list managed resources |
| `explain_stuck_resource` | `fix -v`, always as a dry run | a kubeconfig that may read the resource |
| `import_terraform_state` | `import` | a state file under `--dir` |
| `check_provider_upgrade` | `upgrade` | files |
| `find_known_failure` | `known` | nothing |

For clients with a JSON configuration, such as Claude Desktop and Cursor:

```json
{
  "mcpServers": {
    "crossplane-doctor": {
      "command": "crossplane-doctor",
      "args": ["mcp", "--dir", "/path/to/your/compositions"]
    }
  }
}
```

A desktop app often has a shorter `PATH` than your shell. If it can't find the program, or `rebuild_test` can't find `crossplane` or `docker`, use the full path as `command` and add an `env` entry with your `PATH`.

What the assistant can do and see:

- **It changes nothing.** No tool passes `--apply`, `--fix` or a flag that writes a file, and a value from the assistant can't become a flag. An assistant that also has a terminal can still run the printed commands there, if you let it.
- **Files:** only under `--dir`, links included. The default is the directory the client starts it in.
- **Cluster:** what your kubeconfig user may read, in the context you choose. The assistant can't pick another one.
- **Your AI provider gets the answers.** They can hold resource names, cloud IDs with a subscription or account number, and error messages. Generated passwords and values that a Terraform state marks as sensitive are left out.
- **Docker:** `rebuild_test` and `render` start the function images your files name, like `crossplane render` does. Use them on files you trust.

One answer is at most 60 KB; a longer one is cut and says so. `rebuild_test` can take minutes on a large repository. It reports progress, and a client can cancel it.

### hashid nacl-rule

```sh
crossplane-doctor hashid nacl-rule --nacl ID --rule N --egress=true|false --protocol P
```

Computes a cloud ID that a Terraform provider derives by hashing instead of reading back. For a network ACL rule that is `nacl-` plus the CRC-32 of `<nacl-id>-<rule-number>-<egress>-<protocol>-`, exactly as the Terraform AWS provider formats it. Use it when a wedged rule needs its external-name:

```text
$ crossplane-doctor hashid nacl-rule --nacl acl-0fe2a88c9076d3be6 --rule 100 --egress=false --protocol=-1
nacl-989123708
```

`--protocol` is the protocol as configured (`-1`, `tcp`, `6`, ...); the string matters.

## The recovery steps explained

**Locked by `external-create-failed` or `external-create-pending`.** Look in the cloud console or CLI first.

- If the cloud resource exists, `crossplane.io/external-name` must hold its name (or, for ID-format kinds, its full ID). `fix` takes the current annotation, then `spec.forProvider.name`, then `metadata.name`, which is right for most providers whose external-name is the resource name. Pass `--external-name` when that guess is wrong. For provider-generated kinds (the identity dataset says the cloud assigns the ID) it doesn't guess: you have to pass the real name or ID. `fix` prints lookup hints for the kinds it knows how to find (subnets, Azure resources, NACL rules) and the known upstream issues for the kind.
- If it doesn't exist, removing the lock lets the provider create it, or finish a delete.

Pinning external-name does not stop the external-create-pending lock: of the upjet providers only provider-upjet-aws enables deterministic external names, since v2.11.0 ([#2265](https://github.com/crossplane-contrib/provider-upjet-aws/pull/2265)). Pinning only protects against the lost-external-name case; a create that never records its result still wedges and still needs `fix`.

The apply step sets external-name, removes both lock annotations and adds `crossplane-doctor/unwedged-at`. That last annotation matters: providers ignore changes to the `external-create-*` annotations, so removing the lock alone doesn't trigger a reconcile, and a locked resource isn't requeued on its own. On the test cluster, removing the pending annotation left the resource sitting there until another annotation changed.

If a Composition sets external-name on the resource, it has to set the same value, or Crossplane puts the wrong one back. If a GitOps tool applies the managed resource directly, pause it or fix the value in Git first.

**Stuck deleting while paused.** `fix` removes `crossplane.io/paused` so the provider can delete the cloud resource and drop the finalizer itself.

**Stuck deleting for another reason.** Read the Synced condition and the events (`kubectl describe`). Usually the cloud API refuses the delete because something still depends on the resource; delete that first.

**Last resort: removing finalizers.** Only once you have confirmed in the cloud console that the resource is gone, or you deliberately want to keep it unmanaged. Kubernetes then drops the object straight away. If the cloud resource still exists it is orphaned: Crossplane forgets it and nobody deletes it.

## Live fixes and GitOps

`fix` changes the cluster, `lint --fix --apply` changes Git. With ArgoCD, tested on ArgoCD 3.6 (annotation tracking, `selfHeal: true`) with a managed object:

| What happens | Result |
|---|---|
| You set `crossplane.io/external-name` live, and Git does not set it | The annotation stays and the app stays `Synced`. |
| You change it live, and Git sets a different value | Self-heal reverts it within about 30 seconds. |
| Git later pins the same value that is live | Nothing changes, the app stays `Synced`. |
| Git later pins a different value | Git wins and overwrites the live value. The pin must be the real name. |

`fix` tells you where you stand: it shows a **Git** block when the object is managed by ArgoCD (tracking annotation) or Flux (labels), or built by a Composition. The block names the application, the Composition and the resource inside it, and the follow-up: run `lint --diff`, then `lint --fix --apply`, in the repo that holds it. For kinds whose ID the cloud assigns it says there is nothing to pin in Git.

So: fix the live resource first, then merge the Git pin (workflow 5). A pin made from the same source as `metadata.name` is the name the provider used, so the two agree.

For managed resources that you declare directly in Git, and whose annotation you want to set live only, tell ArgoCD to ignore it:

```yaml
spec:
  ignoreDifferences:
    - group: ec2.aws.upbound.io
      kind: Subnet
      jsonPointers: ["/metadata/annotations/crossplane.io~1external-name"]
  syncPolicy:
    syncOptions: ["RespectIgnoreDifferences=true"]
```

Resources that Crossplane creates from a Composition are not applied by ArgoCD, so a live fix there causes no sync difference. Check that your Crossplane setup does not copy ArgoCD's tracking label onto them (use annotation tracking).

Flux has no `ignoreDifferences`. To keep a live external-name annotation, put the annotation `kustomize.toolkit.fluxcd.io/ssa: IfNotPresent` on the object in Git (verified live with Flux 2.6). Flux then only sets the object's fields when it is created. Annotating the live object does not help, because Flux reads the setting from Git.

## Permissions

Only some commands work for everyone. Most need rights that usually only a platform admin has, and the tool tells you when you lack them.

| Command | What it needs |
|---|---|
| `lint` (files), `explain`, `hashid`, `version`, `help` | Nothing. They work offline. |
| `scan` | List on the managed resources: cluster-wide, or in one namespace with `-n NAMESPACE`. API discovery, which every logged-in user may call, finds the resource types, so listing CRDs is not needed. |
| `fix` (dry run) | Get on the resource. A dry run also tells you if `--apply` would be refused. |
| `fix --apply` | Patch on the resource (annotations; finalizers only with `--remove-finalizers`). |
| `lint --cluster` | Get and list on Compositions (`apiextensions.crossplane.io`), which are cluster-scoped. |

The built-in Kubernetes `view` and `edit` roles do not cover managed resources. `scan` needs the Crossplane `crossplane-view` ClusterRole (read) and `fix` needs `crossplane-edit` (patch), bound in the namespace (RoleBinding) or cluster-wide (ClusterRoleBinding). Verified on Crossplane 2.5.

```sh
kubectl create rolebinding me-crossplane-view --clusterrole=crossplane-view --user=ME -n NAMESPACE
kubectl create rolebinding me-crossplane-edit --clusterrole=crossplane-edit --user=ME -n NAMESPACE
```

For the whole cluster use `kubectl create clusterrolebinding` with the same flags and no `-n`.

What you see when rights are missing:

- Resource types you cannot list are summarised in one warning, the scan says how many types it could check (`2 of 4 ... checked`) and exits 2. Nothing is reported as "all clear" when it could not look.
- `fix --apply` stops with a message that you are not allowed to patch, and a dry run warns about it. Hand the steps, or the plan file from `scan --write-plan`, to someone who can.
- Expired credentials say so (`az login`, then `kubelogin` on AKS) instead of "not allowed".
- Crossplane v1 managed resources are cluster-scoped, so a namespace-only user sees little. Namespaced managed resources (the `.m.` API groups of Crossplane v2) can be read and fixed with `-n`.

A minimal setup. Read access is what the `crossplane-view` ClusterRole already gives; to allow fixes, add a role like this for the provider groups you want to cover:

```yaml
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRole
metadata: {name: crossplane-doctor-fix}
rules:
  - apiGroups: ["ec2.aws.upbound.io", "storage.azure.upbound.io"]   # your provider groups
    resources: ["*"]
    verbs: ["get", "list", "patch"]
```

## Alerting with a CronJob

[`deploy/cronjob.yaml`](deploy/cronjob.yaml) runs `scan` every 15 minutes in `crossplane-system`. Its ServiceAccount is bound to `crossplane-view`, plus a small ClusterRole that can list CRDs (no longer needed since v0.3.1, which finds the resource types through API discovery; harmless to keep). `crossplane-view` is the read-only ClusterRole that Crossplane's RBAC manager maintains: it aggregates every role labelled `rbac.crossplane.io/aggregate-to-view: "true"`, and the RBAC manager creates one of those for each installed provider, covering that provider's managed resource types. So the job can read all managed resources without a per-provider list, and it cannot read Secrets. A Job that finds stuck resources exits 1 and shows as Failed, so anything that already watches Job status (kube-state-metrics' `kube_job_status_failed`, for example) picks it up. To also post to Slack, create the optional Secret:

```sh
kubectl -n crossplane-system create secret generic crossplane-doctor-slack \
  --from-literal=webhook-url=https://hooks.slack.com/services/...
```

There is no published image. Build your own from the [`Dockerfile`](Dockerfile) and replace `ghcr.io/OWNER/crossplane-doctor:latest` in the manifest:

```sh
docker build -t ghcr.io/<you>/crossplane-doctor:latest .
docker push ghcr.io/<you>/crossplane-doctor:latest
kubectl apply -f deploy/cronjob.yaml
```

This needs the RBAC manager, which the Crossplane Helm chart deploys by default. If you installed Crossplane under another release or chart name, the role is called `<name>-view`: change `roleRef` in the manifest.

Checked on a k3d cluster with Crossplane 2.5 and provider-nop: the ServiceAccount could list both nop resource types and CRDs, `kubectl auth can-i list secrets --as=system:serviceaccount:crossplane-system:crossplane-doctor -A` returned `no`, `scan` as that account found the stuck resources, and `fix` got `forbidden`.

## Identity data

The binary embeds an identity dataset for the upjet Azure, AWS and GCP providers: 2302 resource kinds with how each one derives its external-name, whether that value is pinnable, the ID template the provider builds, the wedge risk when the ID is lost, and known upstream issues. It is generated from the `config/externalname.go` files and the generated API types of provider-upjet-azure v3.0.0, provider-upjet-aws v2.11.0 and provider-upjet-gcp v3.2.0 (Apache-2.0); [`dataset/SOURCE`](dataset/SOURCE) names the generator run. `lint`, `scan`, `fix`, `import` and `explain` all use it.

`lint` reports four things, in this order of confidence:

- **provider-generated** kinds (`RoleAssignment`, `Subnet`, ...): on AWS and GCP any pin is an error, because the cloud assigns the ID and a pinned value is never the real one. On Azure the kind still needs a pin, but a full ID starting with `/subscriptions/`, because a bare name breaks every Observe.
- **name / parameter / templated** kinds that are pinnable: no pin gets the "not pinned" warning; a pin starting with `/subscriptions/`, `arn:` or `projects/` is an error, because these kinds take the bare name and the provider builds the full ID from its template.
- **not pinnable / computed / custom** kinds: no finding. Zero false positives matters more than coverage.
- **kinds not in the dataset**: no finding.

To lint a provider the dataset does not cover, or to change a rule for one kind, pass `--exceptions my-exceptions.yaml` to `lint`. Entries in that file are checked first and override the dataset for the kinds they list:

```yaml
providers:
  - group: azure.upbound.io          # also matches web.azure.upbound.io etc.
    kinds:
      - kind: LinuxFunctionApp
        idPrefix: /subscriptions/    # a pin must produce a full ID
        why: ...
      - kind: RoleAssignment         # no idPrefix: skipped entirely
        why: GUID assigned by Azure
```

## Limits

- `lint` reads patch-and-transform only. Steps that use other functions (go-templating, KCL and so on) are counted in a note and not checked. For those, lint the output of `crossplane render`.
- The ID check is a heuristic: a pin passes when its literal value or format string starts with the expected prefix. A pin copied from a field that already holds the full ID is reported anyway.
- Providers that aren't in the dataset aren't linted at all, since their external-name formats vary too much to guess. Use `--exceptions` to cover one.
- `scan` lists every managed resource type once per run. On clusters with very many resources that is a lot of API calls; there is no paging or caching.
- `fix` guesses the external-name from the object. Check it against the cloud before you `--apply`.
- Tested against Crossplane 2.5 with provider-nop on k3d, and with unit tests. Not tested against a real cloud provider in this repo.

## Feedback

Hit a stuck case this tool doesn't catch or explains badly? [Open an issue](https://github.com/efekaya-devops/crossplane-doctor/issues/new?template=stuck-case.yml) with the scan output. Questions and ideas go in [Discussions](https://github.com/efekaya-devops/crossplane-doctor/discussions).

## License

Apache-2.0, see [LICENSE](LICENSE).

Background and help: https://efekaya.io
