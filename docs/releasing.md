# Releasing

How a version of a4s is made, and why a host can believe it. For how a host gets one, see
[upgrading](upgrading.md).

## What a release is

One signed file, `release.dsse`, and what it lists:

| Part | Made by | Where from |
| --- | --- | --- |
| `a4s`, `a4s-convert` | this repository | the release |
| containerd, runc, CNI plugins, Caddy, sops | their projects | their own releases, by address and checksum in [`release/parts.json`](../release/parts.json) |

It is a [DSSE](https://github.com/secure-systems-lab/dsse) envelope around a manifest: the
version, the commit, and for each part its address, size, SHA-256 and the files it becomes.
Also in a release: the manifest without its envelope, `SHA256SUMS`, an inventory of the
modules in `a4s` (CycloneDX), the install scripts, and a build provenance of GitHub for each file
(`gh attestation verify <file> --repo arcbjorn/a4s`).

## Two machines have to agree

1. A maintainer's machine builds the release and signs the manifest. The key is never on
   GitHub.
2. The signature goes into the message of the tag.
3. The workflow of the tag makes sure that this very code [went through CI](../scripts/check-ci.sh), builds the same
   commit again and compares: the signature only fits
   if every file is the same, byte for byte. If not, nothing is published.

So a stolen GitHub account cannot publish what a host would take, and a changed compiler on
the maintainer's machine shows as a build that does not fit. Builds are reproducible for that:
the exact Go of `.go-version`, no paths, no build time but that of the commit.

## Making one

```bash
# 1. CHANGELOG.md: a section "## v0.3.0 (date)" with what somebody has to know. Push it.
# 2. When the checks of that commit are green:
./scripts/release.sh v0.3.0 --key /path/to/release-1 --dry-run
./scripts/release.sh v0.3.0 --key /path/to/release-1
```

CI has the last release write a history and this one read it (`scripts/check-replay.sh`), and compares
every field of an event with it. A field that was written once is written the same way for good.

- `--from v0.2.4`: hosts have to run at least that version before. Without it, any version with
  the same or the last minor number will do.
- `--security`: it closes a known hole. Hosts report `a4s_update_security` until they run it.
- `v0.3.0-rc.1` is a preview. The channel `stable` does not follow it; a host can name it.
- **A release is never made twice.** Whatever is wrong with one is put right by the next number.

Version numbers: a new minor number may change the form of the event log or need new options. A
patch does neither, and can be installed without reading anything.

A new version of another project's part is a change of `release/parts.json` and a new release.
Take the checksum from that project and compare it with the file.

## The keys

`release/keys/` has the public keys that every a4s is built with. There are two: one signs, and
the other one waits somewhere else.

- **One is lost or stolen:** sign the next release with the other one, and in it replace the
  first by a new one. Every host still knows the second.
- **Both are lost:** hosts take nothing more by themselves. The next version has to be installed
  by hand on each, with `scripts/upgrade.sh`.

`a4s keygen --out release-3` makes a key.
