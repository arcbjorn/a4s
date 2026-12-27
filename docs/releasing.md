# Releasing

How a maintainer publishes a version of a4s, and what makes a release trustworthy. [Upgrading](upgrading.md) covers how
a host installs one.

## Publish a release

1. Add a section `## v0.6.0 (DATE)` to `CHANGELOG.md`. It becomes the release notes. Push it to `master`.
2. Wait until the `ci`, `install` and `kubernetes` workflows have passed for this code.
3. Run the script, first with `--dry-run`, which builds and signs but pushes no tag:

```bash
./scripts/release.sh v0.6.0 --key /path/to/release-1 --dry-run
./scripts/release.sh v0.6.0 --key /path/to/release-1
```

The script stops if the working tree has changes, `HEAD` is not `origin/master`, the tag exists, the changelog section
is missing, or a [workflow did not pass](../scripts/check-ci.sh).

| Option | Effect |
| --- | --- |
| `--from v0.4.2` | Oldest version that can update directly. Default: the same or the previous minor version |
| `--security` | Marks a fixed vulnerability. Hosts report `a4s_update_security` until they run the release |
| `--key-id release-2` | Name of the signing key. Default: `release-1` |

| Version | Meaning |
| --- | --- |
| `v0.6.0` | Can change the event log format or need new options. The changelog says what to do |
| `v0.6.1` | Changes neither, and needs no preparation |
| `v0.6.0-rc.1` | Preview. The `stable` channel ignores it. A host can request it by name |

A version is never published twice. Fix a faulty release with the next patch version.

## How a release is verified

| File | Contents |
| --- | --- |
| `release.dsse` | Signed manifest in a [DSSE](https://github.com/secure-systems-lab/dsse) envelope: version, commit, and the URL, size and SHA-256 of each part |
| `a4s`, `a4s-convert`, `a4s-kube` | Binaries built from this repository |
| `release.json`, `SHA256SUMS`, `a4s.cdx.json` | Manifest without signature, checksums, module inventory (CycloneDX) |
| `install.sh`, `uninstall.sh`, `install-kube.sh`, `remove-kube.sh` | Scripts |

containerd, runc, the CNI plugins, Caddy, sops and the Kubernetes add-on are not in the release. The manifest pins them
by URL and SHA-256 from [`release/parts.json`](../release/parts.json).

1. A maintainer's machine builds the release and signs the manifest. GitHub never has the key.
2. The tag message carries the signature.
3. The [release workflow](../.github/workflows/release.yml) rebuilds the same commit and publishes only if the signature
   matches its own build. It needs no key, and adds a provenance attestation for each file.

Neither a stolen GitHub account nor a compromised compiler on the maintainer's machine can publish an accepted release
alone. Builds are reproducible: pinned Go version, no local paths, and the commit time as build time.

## Update a bundled program

Change its version, URL, size and SHA-256 in `release/parts.json` and publish a release. Compare the checksum of the
project with the downloaded file.

## Manage the signing keys

Every binary contains the public keys in `release/keys/`. One key signs, the other is stored offline in another place.

| Event | Action |
| --- | --- |
| One key is lost or stolen | Create a key with `a4s keygen --out release-3`. Replace the lost `.pub` file in `release/keys/`, and sign that release with the remaining key |
| Both keys are lost | Hosts accept no further release. Install the next version on each host with `scripts/upgrade.sh` |
