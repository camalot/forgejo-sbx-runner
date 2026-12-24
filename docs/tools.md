# Tools manifest (`tools.yml`)

Every sandbox boots a clean Windows image, so the tools a job needs have to be
put there. `tools.yml` is the host-side list of what to provide. Adding a tool
is a manifest edit, not a code change.

## How it works

1. `sbx-runner tools sync` downloads each tool once, checks its SHA-256,
   and stores it in `<data_dir>\toolcache\<name>\<version>\<file>`.
2. Each sandbox gets that folder as `C:\sbx\tools`, **read-only**.
3. At boot, `bootstrap.ps1` installs the selected tools from `C:\sbx\tools` onto
   the guest's local disk (`C:\tools\<name>`), adds their directories to `PATH`,
   and then starts the runner.

Nothing is downloaded per job. A tool that is missing from the cache stops the
cycle before a sandbox is booted, with a message pointing at
`tools sync`.

## Commands

| Command | Does |
| --- | --- |
| `tools init [--force]` | Writes the default `tools.yml` that ships with this release. Refuses to overwrite without `--force`. |
| `tools edit` | Opens `tools.yml` in `$VISUAL`, `$EDITOR` or notepad, then validates it. |
| `tools path [--cache]` | Prints the manifest path, or the cache directory. |
| `tools list` | Shows each tool, its source, profiles, and whether it is in the cache. |
| `tools sync [--profile p]` | Downloads and verifies the tools (the old name `provision-tools` still works). |
| `tools update [tool...] [--dry-run] [--yes]` | Finds newer versions of winget and xget tools and re-pins them; see below. |
| `tools diff` | Compares your file with the defaults of this release. |

## The default tools

`tools init` writes these, pinned to a version and SHA-256 that were checked
when the release was made:

`forgejo-runner` (the runner, from `Crown0815/Forgejo-runner-windows-builder`),
`git`, `node`, `curl`, `wget`, `unzip`, `zip`, `yq` and `jq`. PowerShell 7 is not
in the list: winget's default package for it is an MSIX, which cannot be
installed in the sandbox (no Store, no per-user packages). Add it from an MSI or
zip source if you need it.

Several of these are plain `source:` URLs with a pinned hash, which `tools update`
does not manage. To bump one, change the version in its URL (and `path_add`) and
recompute the hash:

- `git` is PortableGit, a self-extracting archive from github.com/git-for-windows/git,
  not MinGit, so `shell: bash` steps have `bash`, `bzip2`, `grep`, `gzip`, `sed` and the
  coreutils (in `usr\bin`, which Git bash finds; they are not on PATH for `pwsh` or
  `cmd` steps). Take the hash from the release page.
- `node` is the nodejs.org zip, not winget's MSI: extracting a zip takes seconds and
  the MSI took about 135 s in the sandbox. Take the hash from `SHASUMS256.txt`.
- `curl` and `wget` are zips; curl.se publishes no checksum for its Windows zips, so
  the pinned hash was computed from the download.
- `unzip` and `zip` are MSYS2 packages (Info-ZIP 6.0 and 3.0, with the distribution's
  patches). They are unpacked into the git tool directory, so `shell: bash` steps
  find them in `/usr/bin`. They use the MSYS runtime that PortableGit ships and
  Windows' built-in `tar.exe`, which reads the `.zst` packages, and they run after
  `git`. For a newer version take the file name from repo.msys2.org/msys/x86_64/.
  There is no `unrar`: the maintained option is 7-Zip, which is not in the defaults.

Architectures: the defaults carry amd64 values plus an `arm64:` block for
`forgejo-runner`, `git`, `node`, `curl`, `yq` and `jq` (see
[Architectures](#architectures)). `wget`, `unzip` and `zip` have no arm64 build
in the defaults (the MSYS2 packages exist only for x86_64, and would not match
an arm64 PortableGit), so on an arm64 host `tools sync` and `run` fail naming
them until you remove them from your profiles. The arm64 hashes were computed
from the published downloads; they have not been tried on a real arm64 host.

The defaults will change between releases. They are never applied to an existing
file: run `tools diff` after upgrading to see what is new, and copy entries over
or `tools init --force` into a fresh file.

## Where a tool comes from

Each entry has exactly one of `source`, `winget` or `xget`.

- **`source`**: a URL or path, as described below.
- **`winget`**: a winget package id. `tools sync` runs `winget download --id <id>
  --exact --version <version> --architecture x64` **on the host** and caches the
  installer. winget verifies the installer against its own manifest, and your
  `sha256` then pins what it returned. `file` is required, because the
  installer's name is not known in advance.
- **`xget`**: `owner/repo`. `tools sync` runs `xget install <owner/repo> --tag
  <tag> --binary <file without extension>` on the host and caches the one file
  it produces. `tag` is the release tag and defaults to `version`. `file` is
  required.

winget and xget are only used on the host, by `tools sync` and `tools update`.
Nothing is downloaded or resolved when a sandbox boots, and the guest never
needs either program.

**winget** comes with Windows 11 (App Installer). `doctor` warns if a selected
tool uses winget and it is missing.

**xget** is installed by sbx-runner itself. This release is pinned to one xget
version (the URL, archive SHA-256 and `xget.exe` SHA-256 for each of amd64
and arm64 are in the source, `DefaultXGetPin`; the host's architecture picks one). The first time a tool needs it, sbx-runner downloads that
archive into `<data_dir>\bin`, checks the hash before extracting, extracts only
`xget.exe`, and checks it again. The hash is verified before **every** run, so
an executable that another account replaced is discarded and reinstalled instead
of run. An `xget` on `PATH` is deliberately ignored. For a host that cannot reach
GitHub, set `SBX_RUNNER_XGET` to the path of an xget you trust; `doctor` then
warns that it is unverified. The pinned version changes only with a new
sbx-runner release.

## Updating tools

`tools update` handles `winget` and `xget` entries (plain `source` entries are
skipped, so update those by hand). For each one it:

1. finds the newest version (`winget show`, or the latest GitHub release),
2. downloads it to compute the SHA-256,
3. prints the old and new version and hash, and
4. after you confirm (or with `--yes`), rewrites `version`, `tag` and `sha256` in
   `tools.yml`, keeping your comments.

`--dry-run` stops after step 3. Name tools to update only those:
`tools update node jq`. A tool that cannot be checked is reported and left as it
was. Updating does not touch the cache; run `tools sync` afterwards.

The new hash is whatever the source serves at that moment, so an update trusts
the source. Review the versions before putting them on a production host.

## The manifest file

The manifest lives at `<data_dir>\tools.yml` unless `tools.manifest` says
otherwise. Unknown keys are errors, so a typo such as `sha25` cannot silently
turn off hash checking.

## Format

```yaml
tools:
  - name: forgejo-runner
    version: "13.0.0"
    source: https://example.com/releases/forgejo-runner-windows-amd64.exe
    sha256: 0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef
    kind: copy
    file: forgejo-runner.exe
    path_add: ["."]

  - name: git
    version: 2.47.1
    source: C:\mirror\PortableGit-2.47.1-64-bit.zip
    sha256: fedcba9876543210fedcba9876543210fedcba9876543210fedcba9876543210
    kind: zip
    path_add: [cmd]
    profiles: [base, dotnet]
```

| Key | Required | Meaning |
| --- | --- | --- |
| `name` | yes | Letters, digits, `.`, `_`, `-`. Used in paths, so no separators. Unique. |
| `version` | yes | Same character rules. Part of the cache path, so a new version is a new download. |
| `source` | one of | An `https://` URL, a `file:` URL, or a local or UNC path. |
| `winget` | one of | winget package id, fetched on the host. Needs `file`. |
| `xget` | one of | `owner/repo` on GitHub, fetched on the host. Needs `file`. |
| `tag` | no | xget release tag. Defaults to `version`. Only with `xget`. |
| `sha256` | yes | 64 hex digits. The download is rejected and discarded if it does not match. |
| `kind` | yes | How bootstrap installs it; see below. |
| `file` | with `winget`/`xget` | Name of the cached file. Defaults to the last part of `source`. Set it when the URL does not end in a usable file name. For `copy` tools it is also the name of the installed file. |
| `install` | for `exe`, `script` | Installer arguments (`msi`, `exe`) or a PowerShell snippet (`script`). |
| `path_add` | no | Directories to put on `PATH`. Relative entries are under `C:\tools\<name>`; absolute entries are used as written. Relative entries may not contain `..`. |
| `profiles` | no | Profiles that include this tool. Defaults to `[base]`. |

### Architectures

The values on a tool are for amd64. The sandbox has the same architecture as the
host, so on an arm64 host sbx-runner uses the tool's `arm64:` block instead:

```yaml
  - name: node
    version: 26.12.1
    source: https://nodejs.org/dist/v26.12.1/node-v26.12.1-win-x64.zip
    sha256: b3efd5c7...
    kind: zip
    path_add: [node-v26.12.1-win-x64]
    arm64:
      source: https://nodejs.org/dist/v26.12.1/node-v26.12.1-win-arm64.zip
      sha256: 34567581...
      path_add: [node-v26.12.1-win-arm64]
```

| Key | Meaning |
| --- | --- |
| `arm64` | Optional block. `source`, `sha256`, `file`, `install` and `path_add` replace the tool's own values on arm64; anything left out is inherited. `name`, `version`, `kind`, `winget`, `xget`, `tag` and `profiles` are shared. |
| `arch` | Optional list of architectures the tool's own values serve; default `[amd64]`. Use `[amd64, arm64]` for something that is the same on both (and has no `arm64:` block). |

The block is validated like a tool: a bad arm64 hash is an error even on an
amd64 host. A selected tool with no build for the host's architecture is an error
naming the tool; tools in profiles you did not select are not checked. `winget`
tools ask winget for the host's architecture, and `xget` tools get the release
asset xget picks for this host, so put the arm64 hash in the `arm64:` block
whatever the source.

`tools update` downloads only the host's build, so it rewrites only that
architecture's hash, and says which other architecture's hash it left stale (it
shares the new version). Run it on the other architecture too, or fix that hash by hand.

### Kinds

| Kind | What bootstrap does |
| --- | --- |
| `copy` | Copies the file into `C:\tools\<name>`. For a single portable binary such as `forgejo-runner.exe`. |
| `zip` | Extracts the archive into `C:\tools\<name>`. Fast; prefer it. |
| `msi` | Runs `msiexec /i <file>` with `install` as the arguments (default `/qn /norestart`). Exit codes 0 and 3010 are success. |
| `exe` | Runs the installer with `install` as its arguments. Exit codes 0 and 3010 are success. |
| `script` | Runs the `install` PowerShell snippet. `$ToolFile` is the cached file and `$ToolDir` is `C:\tools\<name>`. |

Installers run in the guest as `NT AUTHORITY\SYSTEM`, so per-user installers,
Store apps and anything that needs a desktop will not work; see DESIGN.md §8.2.
A reboot ends the sandbox, so tools that need one are not supported.

## Profiles

A profile is a named subset of the manifest. `tools.profiles` in
`sbx-runner.yml` lists the profiles installed into every sandbox (default:
`base`), and `tools sync --profile` syncs a different selection. Every
profile selected at run time must be present in the cache.

The runner needs `forgejo-runner.exe` on `PATH` inside the guest, so some
entry in the selected profiles must provide it and add its directory to
`path_add`. Bootstrap fails with a clear message in `out\bootstrap.log` if it
cannot find it.

## Security notes

- The tools share is readable by anything running in the guest, and the guest
  is administrator-level. Never put certificates, signing keys or other secrets
  in a tool. Deliver them as Forgejo secrets at job time.
- Only the account that runs `sbx-runner` can write the tool cache; SYSTEM can
  read it. This stops other local users planting files that every sandbox would
  then install.
- Hashes are checked when a tool is downloaded, not on every boot. Keep the
  cache folder's permissions as `tools sync` sets them.
- `tools.yml` decides what runs as SYSTEM in every sandbox, so treat it like code:
  restrict who can edit it (see the permissions section of setup.md).
