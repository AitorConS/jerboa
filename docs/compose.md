---
layout: default
title: Compose
description: "Run multi-service stacks with jerboa compose: the stack file format, what the parser enforces, how services run and the commands."
nav_order: 5
---

# Compose
{: .no_toc }

## Table of contents
{: .no_toc .text-delta }

1. TOC
{:toc}

---

Jerboa compose is a small, project-local stack format implemented in `internal/compose/`. The daemon runs the stacks and keeps their state; the CLI sends it the compose file.

## File Format

```yaml
version: "1"

services:
  api:
    image: api:latest
    memory: 256M
    cpus: 1
    depends_on: [db]
    networks: [app]
    ip: 192.168.77.10
    environment:
      - PORT=8080
    ports:
      - "8080:8080"
    volumes:
      - data:/var/data
    health_check: "http:8080:/healthz"
    restart: "on-failure:5"

networks:
  app:
    subnet: 192.168.77.0/24

volumes:
  data:
    size: 1G
```

A service can also be reached under other names, and attach to a network
with the long form:

```yaml
services:
  db:
    image: postgres:latest
    networks:
      app:
        aliases: [database, primary]   # extra names for the service
        ipv4_address: 192.168.77.20    # same as `ip:` on the service

networks:
  app:
    ipam:
      config:
        - subnet: 192.168.77.0/24  # same as `subnet:` on the network
```

With the short form (`networks: [app]`), write the names as `aliases:
[database]` on the service itself. A network takes one IPv4 subnet in a
private range and must not overlap the host's own addresses or routes
(see [`network create`]({% link cli-reference.md %}#jerboa-network-create-name)).
`ipam.config[].gateway` is rejected: the
gateway is always the first host of the subnet. An alias shared by several
services is answered with all of them (see
[Service Discovery]({% link getting-started.md %}#service-discovery-guest-dns)).
A network's `driver:` (`bridge` in many Docker Compose files) is accepted and
ignored: every network is the daemon's own switch.

A `health_check` is probed every 10 seconds with a 3-second timeout, and
three failures in a row mark the service unhealthy. An HTTP check passes on
any 2xx or 3xx status and does not follow redirects.

An `image:` that is a file path (`./disk.img`, or a file next to the compose
file) is resolved relative to the compose file, not the current directory.
The daemon accepts a path only from a client on its Unix socket and for a
file the caller owns; see [`jerboa run`]({% link cli-reference.md %}#jerboa-run-image).

## What The Parser Enforces

- `version`, if present, must be `"1"`
- at least one service is required
- every service must define `image`
- `depends_on` targets must exist
- referenced networks must exist in the top-level `networks` map
- every named volume a service mounts must be declared in the top-level `volumes` map
- network and volume names must be valid resource names

## Current Runtime Semantics

- only the first network in `networks:` is actually wired to a service instance
- services reach each other by service name over the daemon's guest DNS (e.g. a `web` service connects to `db:5432`); see [Service Discovery]({% link getting-started.md %}#service-discovery-guest-dns)
- `ip:` pins a service to a static address inside its network's subnet; without it the daemon's IPAM allocates one. Name resolution works either way, so `ip:` is only needed when a fixed address is required
- top-level volumes and networks belong to the stack: `compose up` creates them
  under names scoped to the compose file (`compose-<hash>-<name>`), so two stacks
  never share a volume or a network by naming the same one
- to use a volume or network that already exists outside the stack, declare it
  with `external: true`; it keeps its own name, must already exist and is never
  created or removed by compose (an external volume takes no `size`, an external
  network no `subnet`)
- `compose down --volumes` removes only volumes created by that stack
- the daemon keeps every stack (`compose up` sends it the compose file; the
  daemon creates the volumes and networks, runs the services and records each
  step in `~/.jerboa/compose-projects/` of the user running `jerboad`, which is
  `/var/lib/jerboa/.jerboa/compose-projects/` for the Linux service). Any
  client (another shell, Jerboa Desktop) sees and takes down the same stacks.
  The CLI may also keep a marked copy in `~/.jerboa/compose` (see
  [State Kept By The CLI](#state-kept-by-the-cli)). A stack is
  identified by the canonical path of its compose file; `jerboa compose ls`
  lists them
- a state file an earlier version kept on the client (`~/.jerboa/compose/<hash>.json`,
  or `.jerboa-compose-<hash>.json` next to the compose file) is handed to the
  daemon by the first compose command run for that file (see
  [State Kept By The CLI](#state-kept-by-the-cli)). It is handed over
  only if it is this project's: owned by you and writable by nobody else,
  recording this compose file, naming only networks and volumes with this
  project's `compose-<hash>-` prefix and only services of the compose file, and
  (checked by the daemon) naming each VM by its full ID with the service's name.
  Any other such file is reported as not written by `compose up` for the
  project; `up`, `down`, `ps` and `logs` refuse to act on it until you remove it
- service names follow the same rules as network and volume names (letters,
  digits and `_.-`, starting with a letter or digit), since they become VM names
- the daemon writes the stack's state atomically as resources are created, so a
  failed `up`, or one interrupted by a killed client or daemon, can be cleaned
  with `down`; `up` shows the steps it took before failing
- repeated `down` is safe; failed cleanup retains the remaining resources in
  state, and `down` says so
- one `up`, `down` or state hand-over runs per stack at a time; a second one is
  refused as in progress instead of waiting
- a service's VM stays the stack's when you stop it and `jerboa start` it again,
  although `start` boots it as a new VM with a new ID: the daemon records the
  new ID before booting it, and keeps the stack and service with every VM it
  starts for one, so `ps` shows it and `down` takes it away even if the daemon
  died in between. `jerboa start` of a service's VM is refused while an `up`,
  `down` or hand-over of its stack runs
- an image given as a file must be a disk image: the daemon refuses an ELF
  binary (build it with `jerboa build` first), for `compose up` as for
  `jerboa run`

## Commands

```bash
jerboa compose up stack.yaml
jerboa compose ps stack.yaml
jerboa compose ls
jerboa compose logs stack.yaml api
jerboa compose down stack.yaml --volumes
```

`compose ls` lists every stack the daemon keeps, by compose file path, with
its number of services and how many are running.

`compose down` flags: `--volumes` also removes the volumes the stack created,
and `--force` sends SIGKILL at once instead of stopping the services
gracefully. `compose logs --raw` prints the output with its terminal control
sequences.

Current limits:

- `compose logs` is snapshot-only
- there is no `compose logs -f`

## Ordering

Startup order is computed with topological sort from `depends_on`.

Services are removed in alphabetical order. Startup dependencies do not currently
determine shutdown ordering.

<a id="upgrading-existing-stacks"></a>

## State Kept By The CLI

Jerboa 0.1.0 is installed afresh: there is no upgrade from 0.64.0 or earlier,
and the VMs and images of that line do not run on it. Take stacks down with
the old version (`jerboa compose down`) before you replace it, and rebuild
their images.

The CLI still recognizes the state files that compose kept on the client
before the daemon kept stacks (`~/.jerboa/compose/<hash>.json`, or
`.jerboa-compose-<hash>.json` next to the compose file). The first compose
command for a compose file (`ps`, `up`, `down` or `logs`) hands such a state
to the daemon, under the checks listed in
[Current Runtime Semantics](#current-runtime-semantics); a state file next to
the compose file is then removed. The file in `~/.jerboa/compose` stays,
marked as a copy of the daemon's project, and every compose command brings it
up to date (and removes it once the stack is down). A marked copy is never
handed over again; the file is marked only once the daemon holds the state,
so an interrupted hand-over is simply done again. A stack whose compose file
was deleted or no longer parses is handed over too, so `jerboa compose down
<path>` with the file's old path still takes it down. If two different states
exist for one stack (one in `~/.jerboa/compose`, one next to the compose
file), nothing is handed over: the command names both files, and you remove
the one that is not current.
