# Tools manifest (`tools.yml`)

Every sandbox boots a clean Windows image, so the tools a job needs have to be
put there. `tools.yml` is the host-side list of what to provide. Adding a tool
is a manifest edit, not a code change.

## How it works

1. `sbx-runner provision-tools` downloads each tool once, checks its SHA-256,
   and stores it in `<data_dir>\toolcache\<name>\<version>\<file>`.
2. Each sandbox gets that folder as `C:\sbx\tools`, **read-only**.
3. At boot, `bootstrap.ps1` installs the selected tools from `C:\sbx\tools` onto
   the guest's local disk (`C:\tools\<name>`), adds their directories to `PATH`,
   and then starts the runner.

Nothing is downloaded per job. A tool that is missing from the cache stops the
cycle before a sandbox is booted, with a message pointing at
`provision-tools`.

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
| `source` | yes | An `https://` URL, a `file:` URL, or a local or UNC path. |
| `sha256` | yes | 64 hex digits. The download is rejected and discarded if it does not match. |
| `kind` | yes | How bootstrap installs it; see below. |
| `file` | no | Name of the cached file. Defaults to the last part of `source`. Set it when the URL does not end in a usable file name. |
| `install` | for `exe`, `script` | Installer arguments (`msi`, `exe`) or a PowerShell snippet (`script`). |
| `path_add` | no | Directories to put on `PATH`. Relative entries are under `C:\tools\<name>`; absolute entries are used as written. Relative entries may not contain `..`. |
| `profiles` | no | Profiles that include this tool. Defaults to `[base]`. |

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
`base`), and `provision-tools --profile` syncs a different selection. Every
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
  cache folder's permissions as `provision-tools` sets them.
