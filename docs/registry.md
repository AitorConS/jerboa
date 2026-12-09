---
layout: default
title: Image registry
description: "Share unikernel images through registry.jerboa.dev: log in with GitHub, push, pull, and use it from CI."
nav_order: 12
---

# Image registry

`registry.jerboa.dev` stores Jerboa images so they can be run on any machine.

## How it works

The registry doesn't store disk images. It stores each image's **recipe** and the files it was built from:
- **The recipe** records the exact `mkfs` manifest, the kernel toolset version and the disk's digest.
- **On pull:**
  1. Your daemon fetches the files it doesn't have yet.
  2. It assembles the disk locally with that toolset's `mkfs`.
  3. It checks the result byte-for-byte against the published digest.

Because of this, pushes and pulls move only what changed:
- A new version of an app uploads and downloads only the files that differ.
- A runtime already used by any image on the registry (Node, Python…) is stored once and fetched once per machine.

### Images of the Rust kernel

An image built for the Rust kernel (`jerboa build --kernel jerboa`) has no `mkfs` that rebuilds its disk elsewhere, so its recipe carries the disk itself, cut into chunks of 1 MiB:
- **The recipe** lists the disk in order, each chunk by its SHA-256, and says how many chunks of zeros lie between them. Its toolset version is `jerboa-disk/1`, which is how the hub shows it.
- **On push** only the chunks that hold data are uploaded, and a chunk the registry already has, from this image or another, is not uploaded again.
- **On pull:**
  1. Your daemon fetches the chunks it doesn't have yet.
  2. It writes them where the recipe places them, leaving the zeros as holes. No tool runs on what was downloaded.
  3. It checks the disk byte-for-byte against the published digest, and stores it as an image of the Rust kernel.

Clients that predate these recipes refuse them with an invalid toolset version instead of pulling them.

## Log in

```sh
jerboa login
```

`login` shows a code to enter at `https://github.com/login/device`. Once you approve it, the registry links your GitHub account. You can push to:
- your user, as `<your-login>/<repository>`;
- any organization you belonged to when you logged in.

Pulling public images needs no login.

The credential is saved in `~/.jerboa/credentials.json` (mode 0600) and stays with the CLI. For each push, the daemon only receives a token that is valid for 15 minutes and that one repository.

## Push

Name the image after its repository, then push:

```sh
jerboa build . --name web
jerboa tag web:latest aitorcons/web:v1
jerboa push aitorcons/web:v1
```

Before uploading, the push rebuilds the disk from the recipe on your machine. That way it never publishes an image that others couldn't rebuild.

### Several platforms under one tag

Build and push the image once per platform, then tag an image index of them:

```sh
jerboa build . --name web --platform linux/amd64 && jerboa tag web:latest aitorcons/web:v1-amd64
jerboa push aitorcons/web:v1-amd64
jerboa build . --name web --platform linux/arm64 && jerboa tag web:latest aitorcons/web:v1-arm64
jerboa push aitorcons/web:v1-arm64
jerboa push --index aitorcons/web:v1 aitorcons/web:v1-amd64 aitorcons/web:v1-arm64
```

`jerboa pull aitorcons/web:v1` then pulls the image for the machine it runs on
(`linux/arm64` on Apple silicon), and `--platform` picks another. Clients up to
v0.56.0 pull the `linux/amd64` image. In CI, a matrix job per platform pushes
`v1-<arch>`, and a last job composes the index; the images it lists can live in
other repositories of the same registry, named by tag or digest.

Images built before Jerboa recorded recipes have none and must be rebuilt before they can be pushed. `jerboa images inspect <image>` shows the recipe digest, and `jerboa images recipe <image>` prints the recipe itself.

## Pull and run

```sh
jerboa pull aitorcons/web:v1
jerboa run aitorcons/web:v1 -p 8080:8080
```

After a successful pull, the daemon tells the registry that the repository was pulled, without credentials, so the hub can show an approximate pull count. Each address counts once per repository every 10 minutes. Set `DO_NOT_TRACK=1` (for the CLI or the daemon) to skip it.

A pull by digest also checks that the repository you named has published that recipe, so `aitorcons/web@sha256:…` never runs another repository's image.

A reference is `[registry/]namespace/repository[:tag|@sha256:<digest>]`:
- The registry defaults to `registry.jerboa.dev`. A registry is a host name or an IP address with an optional port (an IPv6 address goes in brackets). It is read in lowercase, and a trailing dot or a `:443` port is dropped, so `REGISTRY.JERBOA.DEV:443/jerboa/web` is the same image as `jerboa/web` and is held to the same signing rule.
- The tag defaults to `latest`.
- A digest names an exact recipe and never changes.

### Signed images

A push by a [trusted publisher](#github-actions-without-a-token) (a GitHub Actions job with `permissions: id-token: write`, pushing with the job's OIDC token) is also **signed** with [Sigstore](https://www.sigstore.dev/), keyless: GitHub vouches for the job's repository, workflow and ref, Fulcio certifies a one-time key for them, and the signature goes into the public Rekor log. Two attestations are stored with the image:
- its **provenance**: the repository, commit, workflow and run that pushed it (SLSA v1);
- its **SBOM**: the CycloneDX document `jerboa build` recorded (see [What a build produces]({% link build-concepts.md %}#software-bill-of-materials)).

The registry takes attestations from trusted publishers only, and records the workflow whose OIDC token uploaded them. Pushes with a personal access token, or from a laptop, are not signed. `--sign=false` pushes unsigned, and `--sign` fails where it cannot sign. `push --index` signs the index's provenance. A push signs only what the workflow has not signed yet: pushing the same image or index under another tag (a version and `latest`) adds no attestations.

**Pulls verify signed images on their own.** A pull of an image that has attestations keeps it only if one verifies against the Sigstore trusted root and its certificate names the expected workflow:
1. `--identity <owner/repo[/workflow[@ref]]>`, if given;
2. else the rule of `~/.jerboa/policy.json` for its namespace. The official images under `jerboa/` always have one: they must be signed by `AitorConS/jerboa-images/.github/workflows/publish.yml@refs/heads/main`, whatever the policy file says;
3. else the signer remembered for the repository;
4. else the workflow the registry recorded as their uploader.

The first pull of a repository that verifies **remembers** its signer, as SSH remembers host keys (`~/.jerboa/signers.json`). Later pulls require that workflow: an image signed by another one, or unsigned, is refused, so neither a change of publisher nor stripping the signatures goes unnoticed. If the publisher changed on purpose, forget it and pull again:

```sh
jerboa registry signers                         # what is remembered
jerboa registry signers forget aitorcons/web
```

An unsigned image of a repository with nothing remembered pulls as before; `--verify` refuses it. The check comes first: a pull that fails it downloads nothing and leaves the image store as it was. Check an image without pulling it:

```sh
jerboa registry verify aitorcons/web:v1
jerboa registry verify aitorcons/web:v1 --identity aitorcons/web/.github/workflows/release.yml@refs/heads/main
```

The identity is a GitHub repository (`owner/repo`), optionally narrowed to a workflow (`owner/repo/.github/workflows/release.yml`) and a ref (`…@refs/heads/main`). To pin a namespace's signer up front, add a rule to `~/.jerboa/policy.json`:

```json
{"require": [
  {"namespace": "aitorcons", "identity": "aitorcons/web/.github/workflows/release.yml@refs/heads/main"},
  {"registry": "registry.example.com", "namespace": "acme", "identity": "acme/images"}
]}
```

The Sigstore trusted root is fetched through its TUF repository and cached in `~/.jerboa/sigstore`. The certificate must also say the job ran in that repository (its source repository claim), and the signed statement must name the repository being pulled. A workflow that pushes through a reusable workflow of another repository is certified by Fulcio as the reusable one while its source repository is the caller, so such signatures match no identity and are refused.

### What a pull checks

Every file, pack and recipe a pull downloads is checked against its SHA-256 digest, and the assembled disk is checked against the recipe's digest. Before assembling, the daemon also checks that the recipe's manifest reads only the recipe's own files, so a recipe cannot make `mkfs` read anything else on your machine. The recipe of an image of the Rust kernel must list exactly the disk it describes: every chunk once in its place, each the size of that place, and no file it does not use.

The image's run defaults are checked too, because they reach the hypervisor's command line: a memory size such as `256M`, `1G` or `512Mi` (or a bare number of MiB) from 1 MiB to 1 TiB, at most 256 CPUs, and a VM disk of at most 16 TiB. A recipe with anything else is refused, and so is running a stored image whose defaults break these rules.

Before it downloads any file, the daemon checks what the recipe asks for against its limits: at most 100000 files, adding up to at most 64 GiB, and a disk (and a VM disk the image asks for) of at most 64 GiB. A recipe beyond one is refused with the name of the variable that raises it: set `JERBOA_PULL_MAX_BLOBS`, `JERBOA_PULL_MAX_BYTES` or `JERBOA_PULL_MAX_DISK_SIZE` (for example `128G`) in the daemon's environment and restart it. A pull also stops before downloading when the files it lacks and the disk it assembles do not fit in the free space of the daemon's filesystems; free some (`jerboa system prune`) and pull again.

A tag is only as trustworthy as the registry that serves it: the registry decides which recipe a tag points to, unless the pull checks its signature (see [Signed images](#signed-images)). To run exactly the image you reviewed, pull it by digest (`jerboa images inspect` shows it) and pin that digest in scripts and compose files.

## CI

### GitHub Actions, without a token

A GitHub Actions workflow can push without any secret, as a **trusted publisher** of the namespace:

1. On the hub, an admin of the namespace opens *Settings → Trusted publishers* and adds the GitHub repository and workflow file, optionally limited to a branch, a GitHub environment, some events, or one repository of the namespace.
2. The job grants itself `id-token: write`:

```yaml
jobs:
  publish:
    runs-on: ubuntu-latest
    permissions:
      id-token: write
      contents: read
    steps:
      - uses: actions/checkout@v4
      - uses: AitorConS/jerboa/.github/actions/setup-jerboa@main
        with:
          version: 0.64.0
      - run: jerboa build -t aitorcons/web:${{ github.sha }} .
      - run: jerboa push aitorcons/web:${{ github.sha }}
```

When `JERBOA_REGISTRY_TOKEN` is not set and the job may request OIDC tokens, `jerboa push` asks GitHub for one, for the registry's host as audience, and exchanges it for a push token. The registry checks GitHub's signature and that a trusted publisher matches the repository (by id), the workflow, and the branch, environment and event it names. Workflows triggered by pull requests never can push.

On the hub, the tag's page then shows the repository, commit, workflow and run it was pushed from, and the push is [signed](#signed-images). `jerboa registry pat` commands need a login: OIDC only pushes.

`setup-jerboa` installs the given release with [`install.sh`](../scripts/install.sh), verifying its signed manifest, on Linux x86_64 runners. The runner needs `/dev/kvm`, because the daemon runs VMs on Spark over KVM; the action fails at once without it.

### Personal access tokens

Elsewhere, create a personal access token once, on a machine where you are logged in:

```sh
jerboa registry pat create github-actions --namespace aitorcons --expires-in 90
```

A token expires after 90 days unless `--expires-in` (1 to 365 days) says otherwise. `--namespace` (repeatable) limits it to some of your namespaces, and only a token created with `--delete` may delete tags or repositories. A token cannot create other tokens: run `pat create` where you are logged in.

Store the printed token as a secret and expose it as `JERBOA_REGISTRY_TOKEN`:

```yaml
- run: jerboa push aitorcons/web:${{ github.sha }}
  env:
    JERBOA_REGISTRY_TOKEN: ${{ secrets.JERBOA_REGISTRY_TOKEN }}
```

`JERBOA_REGISTRY_TOKEN` is only sent to `registry.jerboa.dev`. For another registry, also set `JERBOA_REGISTRY_HOST` to its host.

To store a token on a machine instead, pipe it in, so it never appears on the command line:

```sh
printf '%s\n' "$TOKEN" | jerboa login --token-stdin
```

`jerboa login --token <pat>` still works, but is deprecated: the token is visible to other users in the process list and stays in the shell history.

### A registry behind Cloudflare Access

A private deployment (a staging registry, say) can sit behind Cloudflare Access, which answers only requests that carry a service token. Set all three:

```yaml
env:
  JERBOA_REGISTRY_ACCESS_HOST: staging.registry.example
  JERBOA_REGISTRY_ACCESS_CLIENT_ID: ${{ secrets.REGISTRY_ACCESS_CLIENT_ID }}
  JERBOA_REGISTRY_ACCESS_CLIENT_SECRET: ${{ secrets.REGISTRY_ACCESS_CLIENT_SECRET }}
```

The token travels in the `CF-Access-Client-Id` and `CF-Access-Client-Secret` headers, over HTTPS, to that host and its subdomains (its CDN) and to no other host, redirects included. It is separate from the registry credential: `JERBOA_REGISTRY_TOKEN` or a login is still needed to push. A daemon that pulls from such a registry needs the same variables in its own environment.

`jerboa registry pat ls` lists your tokens; `jerboa registry pat rm <id>` revokes one.

## Description and README

Each repository can carry a one-line description and a Markdown README, shown on its page on the hub. Set them from the command line or from CI, with the same credentials as a push:

```sh
jerboa registry repo edit aitorcons/web --description "Static web server" --readme README.md
```

Either flag can be used alone. `--readme -` reads the README from standard input.

`--categories` files the repository under up to three of the hub's categories, by slug, replacing the ones it had (`--categories ""` clears them): `databases`, `web-servers`, `networking`, `languages`, `message-queues`, `monitoring`, `security`, `machine-learning`, `developer-tools`, `examples`.

```sh
jerboa registry repo edit aitorcons/web --categories web-servers,examples
```

## Deleting

Delete a tag, or a repository with all its tags, description and README:

```sh
jerboa registry repo rm aitorcons/web:v1
jerboa registry repo rm aitorcons/web
```

Deleting a whole repository asks first; `--yes` skips the question, for scripts. Deleting needs the namespace's owner, an organization admin, or a token created with `--delete`. The hub's repository settings can delete too. `repo rm` needs v0.57.0 or later; with earlier versions, delete on the hub.

## Limits

| Limit | Value |
|---|---|
| Storage per namespace | 10 GiB, counting the files the namespace uploaded first |
| Largest file, compressed | 64 MiB |
| Files per image | 100 000 |
| Tags per repository | 10 000 |
| Description | 200 characters, one line |
| README | 64 KiB |

A recipe that no tag references is deleted after 7 days, along with any files no remaining recipe uses.

Images are public. Snapshots and volumes are not distributed through the registry.

The wire protocol is documented in [Registry protocol]({% link registry-protocol.md %}).
