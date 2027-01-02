# crossplane-doctor

[![ci](https://github.com/efekaya-devops/crossplane-doctor/actions/workflows/ci.yml/badge.svg)](https://github.com/efekaya-devops/crossplane-doctor/actions/workflows/ci.yml)
[![release](https://img.shields.io/github/v/release/efekaya-devops/crossplane-doctor)](https://github.com/efekaya-devops/crossplane-doctor/releases)
[![license](https://img.shields.io/github/license/efekaya-devops/crossplane-doctor)](LICENSE)

Your Crossplane resource won't update and won't delete, and its annotations say `external-create-failed` or `external-create-pending`? This kubectl plugin finds every resource that is stuck like that, tells you why, and gives you the command to run next.

```sh
kubectl krew install crossplane-doctor
kubectl crossplane-doctor scan
```

```text
subnets.ec2.aws.upbound.io/sub-failed  create-failed · not-ready · not-synced
  → needs the cloud ID: find it, then run  crossplane-doctor fix subnets.ec2.aws.upbound.io/sub-failed --external-name '<the ID>' --apply

accounts.storage.azure.upbound.io/acc2  create-failed · not-ready · not-synced
  → crossplane-doctor fix accounts.storage.azure.upbound.io/acc2 --apply   (leave out --apply to preview)
```

`scan` only reads. Nothing changes in your cluster or files until you add `--apply`.

It also checks your Compositions, so new resources don't get stuck this way:

![crossplane-doctor lint finds problems in a composition and shows the fix as a diff](docs/img/xdoc-lint.gif)

More it can do: [predict what comes back after a cluster rebuild](#6-before-you-need-it-what-comes-back-if-the-cluster-is-gone), [bring Terraform resources into Crossplane](#7-you-have-terraform-bring-its-resources-into-crossplane), and [answer these questions through your AI assistant](#9-ask-your-ai-assistant).

## Install

With [krew](https://krew.sigs.k8s.io/), the kubectl plugin manager:

```sh
kubectl krew install crossplane-doctor
kubectl crossplane-doctor scan
```

Or download a binary from the [releases](https://github.com/efekaya-devops/crossplane-doctor/releases).

Or with Go 1.22 or later:

```sh
go install github.com/efekaya-devops/crossplane-doctor@latest
```

Or build from source: `go build -o crossplane-doctor .`

Without krew, put a link with the plugin name on your `PATH` to use it as a kubectl plugin:

```sh
ln -s "$(command -v crossplane-doctor)" /usr/local/bin/kubectl-crossplane_doctor
kubectl crossplane-doctor scan
```

### A shorter name

`kubectl crossplane-doctor` is long to type. Krew installs one name only, so add a short one yourself.

A shell alias, the shortest to type (put it in `~/.zshrc` or `~/.bashrc`):

```sh
alias kxd='kubectl crossplane-doctor'
kxd scan
```

A second kubectl plugin name, `kubectl xdoc`, with a symlink next to the krew one (it follows krew upgrades, because it points at krew's own link):

```sh
ln -s "${KREW_ROOT:-$HOME/.krew}/bin/kubectl-crossplane_doctor" "${KREW_ROOT:-$HOME/.krew}/bin/kubectl-xdoc"
kubectl xdoc scan
```

If you installed the binary yourself, link it as `xdoc` the same way:

```sh
ln -s "$(command -v crossplane-doctor)" /usr/local/bin/xdoc
xdoc scan
```

`scan` and `fix` use your current kubeconfig context, like kubectl. Pass `--context` to pick another one. `fix` prints the cluster address before it does anything.

## Cheatsheet

| I want to | Run |
|---|---|
| Check my Compositions | `crossplane-doctor lint` |
| ...including the templated ones | `crossplane-doctor lint --render` |
| Find two claims that get the same object name | `crossplane-doctor lint --clashes` |
| See the fix for unpinned names | `crossplane-doctor lint --diff` |
| Write that fix to the files | `crossplane-doctor lint --fix --apply` |
| Find what is stuck | `crossplane-doctor scan` |
| Know what comes back if the cluster is lost | `crossplane-doctor amnesia` |
| Bring Terraform resources into Crossplane, read-only | `terraform show -json \| crossplane-doctor import - > observe.yaml` |
| See which kinds change in a newer provider release | `crossplane-doctor upgrade` |
| Look up an error message | `crossplane-doctor known '<message>'` |
| Let an AI assistant ask these questions | `claude mcp add crossplane-doctor -- crossplane-doctor mcp` |
| Know if a kind can be pinned | `crossplane-doctor explain <Kind>` |
| Preview the unsticking of one resource | `crossplane-doctor fix <kind>/<name>` |
| Unstick it | `crossplane-doctor fix <kind>/<name> --apply` |
| Unstick it, the cloud assigns the ID | `crossplane-doctor fix <kind>/<name> --external-name '<ID>' --apply` |
| Unstick many | `crossplane-doctor scan --write-plan plan.yaml`, edit, `crossplane-doctor fix --file plan.yaml --apply` |
| See every cause and step | add `-v` to `scan` or `fix` |
| Get help | `crossplane-doctor help <command>` |

`kubectl xdoc` and `xdoc` work the same, see [A shorter name](#a-shorter-name). Changes are only made with `--apply`; without it everything is a preview.

## Workflows

In the order you need them. Short names (`xdoc`) are in [A shorter name](#a-shorter-name).

### 1. Before you deploy: check your Compositions

```sh
crossplane-doctor lint                  # files in the current directory
crossplane-doctor lint --render         # also the templated ones (needs the crossplane CLI and Docker)
crossplane-doctor lint --diff           # a diff of the fixes, nothing is written
crossplane-doctor lint --fix --apply    # apply them, then commit and open a PR
```

To accept a finding on purpose, put `# xdoc:ignore <rule> -- <reason>` inside the resource.

In CI: `crossplane-doctor lint -o github --baseline xdoc-baseline.json` (see [Lint in CI](REFERENCE.md#lint-in-ci)).

### 2. Something is stuck: find it

```sh
crossplane-doctor scan                  # what is stuck, one line each, and the command to run next
crossplane-doctor explain <Kind>        # can it be pinned? how is its name made?
```

```text
subnets.ec2.aws.upbound.io/sub-failed  create-failed · not-ready · not-synced
  → needs the cloud ID: find it, then run  crossplane-doctor fix subnets.ec2.aws.upbound.io/sub-failed --external-name '<the ID>' --apply

accounts.storage.azure.upbound.io/acc2  create-failed · not-ready · not-synced
  → crossplane-doctor fix accounts.storage.azure.upbound.io/acc2 --apply   (leave out --apply to preview)
```

Add `-v` (or `--verbose`) to `scan` or `fix` for the long output: every cause and every step.

### 3. Unstick one resource

```sh
crossplane-doctor fix <kind>/<name>                                  # dry run: the steps
crossplane-doctor fix <kind>/<name> --external-name <ID> --apply     # do them
```

If the cloud assigns the ID (`explain` says provider-generated), look it up in the cloud first. The dry run lists what you do and what xdoc does, and ends with the command to run next. Finalizers are only removed with `--remove-finalizers`, and only when the cloud resource is gone.

### 4. Unstick many at once

```sh
crossplane-doctor scan --write-plan plan.yaml     # add --kind, -n, --problem, --match to narrow it
$EDITOR plan.yaml                                 # delete entries, fill in names
crossplane-doctor fix --file plan.yaml            # dry run
crossplane-doctor fix --file plan.yaml --apply
```

### 5. Make it permanent

Run step 1 on the Composition that built the resource, and merge the change. The pin writes the same name the provider used, so Git and the cluster agree and it can't wedge this way again. Kinds whose ID the cloud assigns can't be pinned: for those, step 3 is the only fix.

### 6. Before you need it: what comes back if the cluster is gone?

![crossplane-doctor amnesia reports how many cloud resources come back after a cluster rebuild](docs/img/xdoc-amnesia.gif)

```sh
crossplane-doctor amnesia                            # with the examples in the repo
crossplane-doctor amnesia . --claims ../state-alpha  # with the claims you really run
```

It predicts, from the files alone, which cloud resources a rebuilt cluster finds again, which it creates a second time, and which passwords it makes up again, also for resources that appear only after the cloud reports a value. Needs the crossplane CLI and Docker. See [amnesia](REFERENCE.md#amnesia).

### 7. You have Terraform: bring its resources into Crossplane

![crossplane-doctor import turns Terraform state into observe-only Crossplane manifests](docs/img/xdoc-import.gif)

```sh
terraform show -json | crossplane-doctor import - > observe.yaml
grep -A1 '# CHECK' observe.yaml     # what the state did not settle
kubectl apply -f observe.yaml
```

Every resource gets the external-name and the fields its provider needs to find it, and `managementPolicies: [Observe]`: Crossplane reads the resource and never changes or deletes it. Works for Azure, AWS and GCP, offline, and no secret from the state is written. See [import](REFERENCE.md#import).

### 8. Before a provider upgrade: which kinds change?

```sh
crossplane-doctor upgrade compositions/
```

It lists the kinds and API versions in your files that are gone in the provider releases of the [identity data](REFERENCE.md#identity-data), and the kinds that have a newer version there. It doesn't compare fields. See [upgrade](REFERENCE.md#upgrade).

### 9. Ask your AI assistant

```sh
cd my-platform-repo
claude mcp add crossplane-doctor -- crossplane-doctor mcp
```

Then ask "what is stuck in my cluster, and why?" or "which resources would I lose if this cluster is gone?". `mcp` is an MCP server that runs on your machine. It gives the assistant the checks above and no way to change anything: it prints the steps, you run them. What it reads goes to your AI provider, so look at [what the assistant can see](REFERENCE.md#mcp) first.

### Without admin rights

`scan -n <namespace>` reads one namespace. Give the plan file from step 4 to someone who can patch. See [Permissions](REFERENCE.md#permissions).

## Why resources get stuck

Think of a cloakroom. You hand in your coat, and there are two ways to get a ticket:

- **Pinned.** You write your own name on the ticket before you hand in the coat. Whatever happens next, the cloakroom knows which coat is yours.
- **Not pinned.** You wait for the attendant to hand you a numbered ticket. Usually that works. But if you walk off before you get the ticket, you can't prove which coat is yours.

Crossplane has the same problem with cloud resources. Every resource it manages, a subnet or a storage account for example, has a name in the annotation `crossplane.io/external-name`. When your Composition writes that name up front, the resource is **pinned**: Crossplane knows from the start which cloud object it is managing. When it doesn't, the field starts empty, and Crossplane only fills it in after the cloud reports back "created, here is your resource".

That usually works. But if the cloud is slow, or the provider restarts, and the answer gets lost:

1. Crossplane still has no name, so it thinks the resource doesn't exist.
2. It tries to create it again, and the cloud says "already exists".
3. Crossplane locks the resource so it doesn't make duplicates (`external-create-failed`).
4. Now the resource is stuck. It won't update, and it won't even delete, until someone fixes it by hand.

That is the whole story. crossplane-doctor finds these resources, tells you which of those steps happened, and prints the steps to get them unstuck. Its `lint` command checks your Compositions so the names are pinned in the first place.

One catch: you can only pin a name you get to choose. Some kinds, an AWS subnet for example, get their ID from the cloud, like a ticket number the attendant hands out. Those can't be pinned. When the answer gets lost for one of them, the only way out is to look up the real ID in the cloud and put it back. `lint` knows which kinds you can pin and which you can't.

## Questions and problems

Something wrong, or a stuck resource it doesn't explain? [Open an issue](https://github.com/efekaya-devops/crossplane-doctor/issues/new/choose). To change something yourself, see [CONTRIBUTING.md](CONTRIBUTING.md).

## More

Every command, flag, output and the reasoning behind the recovery steps: [REFERENCE.md](REFERENCE.md).
