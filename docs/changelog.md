---
layout: default
title: Changelog
description: "Where to find what changed in each jerboa version, and how the changelog relates to the per-release validation records."
nav_order: 17
---

# Changelog

What changed in each version of Jerboa is recorded in one file at the root of
the engine repository:

**[CHANGELOG.md](https://github.com/JerboaVM/jerboa/blob/main/CHANGELOG.md)**

Each version starts with the changes that can affect an existing setup and
what to do about them, followed by what was added, deprecated, removed, fixed
and hardened. The `Unreleased` section at the top lists what is merged and
will ship in the next version.

Jerboa restarted at **0.1.0** (published on the stable channel in December
2026), on the Spark hypervisor and the Rust kernel only. The versions before
it, up to 0.64.0, ran a C kernel on QEMU or Firecracker (and on Windows inside
WSL2); nothing they installed or built is upgraded in place, and their
entries are in the git history of `CHANGELOG.md`. See
[Coming from 0.64.0 or earlier]({% link getting-started.md %}#coming-from-0640-or-earlier).

Check which version you run, and whether a newer one is published:

```sh
jerboa version
```

It shows the installed CLI and daemon, and the latest version of every
component on the signed stable channel: CLI, daemon, desktop, and the Spark,
kernel and `burrow` that release ships.

## Changelog and release records

- **The changelog** says what changed for someone who uses Jerboa. The release
  notes of a version are its changelog section.
- **[`docs/releases/`](https://github.com/JerboaVM/jerboa/tree/main/docs/releases)**
  holds one record per release with its validation evidence: the candidate
  run, the commits it was built from, file hashes, and what was and was not
  tested. Records up to v0.59.0 also carry that release's notes; later ones
  link to the changelog instead of repeating them. The records of v0.64.0
  and earlier belong to the line before the restart.
- **The release notes published with a release** (`releases/vX.Y.Z/notes.md` on
  `https://releases.jerboa.dev`) are that version's changelog section, taken
  from the engine revision the release was built from.
