# BuildHub

BuildHub v2.1 runs Android and Linux compilation checks against committed or uncommitted source. Existing GitHub Actions remain the release path.

## Controller and worker

The Unix socket supports the `mock` project with `hello`, `slow`, and `fail` targets. The `worker` project has real InstaBox `hello` and `long` probes. The long probe takes about 13 minutes and is intended for lifecycle acceptance. M3 adds the administrator-configured DKTS and DKDS build targets. Windows and macOS targets return `BLOCKED_NO_WORKER`.

```sh
buildhub doctor --json
buildhub submit --project=mock --target=hello --request-key=example-1 --json
buildhub build --project=mock --target=hello --timeout=15s --json
buildhub status JOB_ID --json
buildhub logs JOB_ID --json
buildhub wait --timeout=15s JOB_ID --json
buildhub cancel JOB_ID --json
buildhub usage --json
```

For a real worker check, use `buildhub build --project=worker --target=hello --timeout=90s --json`. To read the next page of a real worker log, pass the previous response's `next_offset` using `buildhub logs --offset=BYTE_OFFSET JOB_ID --json`.

Repeating the same request key and payload returns the same job. Reusing the key with a different payload returns exit code 2. Status, logs and cancel report whether the lookup or request was accepted. Build and wait report the terminal job outcome. A wait timeout returns the job ID with exit code 4, and the job continues running.

The controller uses the official InstaBox API and dispatches one job at a time. It prefers a ready primary and uses a ready standby when the primary is paused, cooling down or unreachable. If both are idle, it requests at most one wake per scheduling pass. Provider rate limits defer dispatch for the reported retry interval. Worker checks and wakes happen on demand for queued jobs or explicit artifact retrieval.

Before dispatch the controller records the selected machine in SQLite. Logs, cancellation, results and remote-only artifacts stay on that machine, including after a controller restart or an ambiguous launch response. Remote job directories under `/data/buildhub/jobs` contain the process marker, build log and atomic result. The controller polls every 15 seconds while an attempt is active and resumes at its saved log offset.

## Source builds and artifacts

On Azure, use the administrator SSH account and run the controller CLI as the service user.

```sh
sudo -u buildhub /usr/local/bin/buildhub submit --project=dkts --target=android --ref=main --json
sudo -u buildhub /usr/local/bin/buildhub wait --timeout=15m JOB_ID --json
sudo -u buildhub /usr/local/bin/buildhub pull JOB_ID --json
sudo -u buildhub /usr/local/bin/buildhub pull --stdout JOB_ID dkts-android.apk
```

The controller fixes the requested Git ref to a commit before queuing it. For DKTS, the worker reads the pinned DKDS commit from `tools/dkds-pin.json`.

For a dirty build through the existing administrator SSH access, first run `buildhub snapshot --repo=CHECKOUT --out=snapshot.tar.gz` on the development machine and note its JSON commit SHA and snapshot SHA-256. Then stream the binary archive to the receiver. This example uses a POSIX shell such as Git Bash.

```sh
ssh -T buildhub-admin sudo -n -u buildhub /usr/local/bin/buildhub receive \
  --project=dkts --target=android --commit=CHECKOUT_SHA --sha256=SNAPSHOT_SHA \
  --request-key=UNIQUE_KEY --json < snapshot.tar.gz
```

Replace `buildhub-admin` with the controller's administrator SSH alias. After enrolling a restricted SSH alias, use `buildhub submit --source=dirty --repo=CHECKOUT --ssh=dk-build --project=dkts --target=android --json` to generate and stream the archive in one command. The archive contains tracked and unignored files as they are on disk. Deleted files are absent. The snapshot receiver checks both archive structure and SHA-256. Symbolic links and submodules are rejected by this snapshot format.

Artifacts up to 150 MiB return to Azure during collection and are verified against the worker's SHA-256. `pull --wake` explicitly authorizes retrieval of a remote-only artifact. Ref archives retain the latest three successful commit groups per project. Dirty artifacts expire after 72 hours. The controller accounts for snapshot and artifact payloads with a transfer budget of 20 GiB per UTC month for each egress side.

## Build and deploy

```sh
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -o buildhub .
sudo install -o root -g root -m 0755 buildhub /usr/local/bin/buildhub
sudo ln -s buildhub /usr/local/bin/buildhubd
sudo ln -s buildhub /usr/local/bin/buildhub-gate
sudo install -o root -g root -m 0644 deploy/buildhubd.service /etc/systemd/system/buildhubd.service
sudo systemctl daemon-reload
sudo systemctl enable --now buildhubd.service
```

The unit expects a dedicated system user and group named `buildhub`. It creates `/var/lib/buildhub` and `/run/buildhub`. The SQLite database uses WAL and the service accepts commands on `/run/buildhub/buildhub.sock`. Administrators can run `sudo -u buildhub /usr/local/bin/buildhub doctor --json` without changing group membership.

Place the workspace API key in `/etc/buildhub/instabox.key` and the existing primary machine ID on the first line of `/etc/buildhub/instabox.machine`. The optional second line is the standby machine ID. Both machines must be accessible to the same workspace key. Each line defaults to Free-only and can end in ` paid` if the operator has explicitly authorized metered use of that machine. The first deployment of this version should keep the original worker first so pre-existing attempts and artifacts retain the correct owner. Keep both files root-owned with mode 0600, and grant the key the `machines:read` and `machines:write` scopes. Systemd exposes the files to the controller through `LoadCredential`. The worker runs with a limited environment and receives no credential values.

Install `deploy/dkts.yaml` and `deploy/dkds.yaml` under `/etc/buildhub/projects/` as root-owned 0600 files. On each InstaBox, provision the dedicated `buildhub-run` system account with a disabled login shell and no sudo membership, and prepare `/data/buildhub` and `/data/buildhub/jobs` owned by the InstaBox API execution user with mode 0700. The supervisor runs repository code under `buildhub-run` in a disposable work directory. After enrolling the standby, restart `buildhubd` and check that `ssh -T dk-build buildhub doctor --json` reports `workers: 2`. With a permitted standby already running, submit a `worker/hello` job while the primary is paused, and verify the attempt's `worker_id` in `buildhub status --json` matches the standby.

## Web dashboard

Open the BuildHub entry in the authenticated Daste dashboard or go to the private Tailscale site's `/buildhub/` path. On first use, set a password using the initial setup link or the original access token. Use the password for subsequent logins. The password is stored as a salted Argon2id hash in `/var/lib/buildhub/web.password` at mode 0600. Changing the password invalidates previous browser sessions. The service reads the root-owned token from `/etc/buildhub/web.token` through `LoadCredential` and uses it for session signing and first-time setup. Set `BUILDHUB_WEB_ORIGIN` in `/etc/buildhub/web.env` to the private HTTPS origin, without a path.

The Go panel binds `127.0.0.1:18781`. Preserve the existing Daste root proxy and add the private subpath with Tailscale Serve.

```sh
sudo tailscale serve --bg --https=443 --set-path=/buildhub http://127.0.0.1:18781/buildhub
```

The dashboard shows resource use, jobs, logs and archived artifacts. Ref builds can be submitted from the job list. Dirty snapshots still use the SSH receiver. Remote-only artifacts require the explicit wake and return action. Routine page reads are served by the controller's local state.

## Developer access from Windows

Use `dk-build` with the dedicated OpenSSH listener on the Azure tailnet address at port 18782. The existing Tailscale SSH service owns port 22. The dedicated listener authenticates the workstation's own Ed25519 key, forces `buildhub-gate`, and only allows local forwarding to `127.0.0.1:18781`. The workstation pins the OpenSSH host key for this port.

Before installing the restricted SSH service, replace the documentation address `192.0.2.10` in both `deploy/buildhub-sshd_config` and `deploy/buildhub-ssh-login.sh` with the controller's IPv4 tailnet address.

```powershell
ssh -T dk-build buildhub doctor --json
buildhub submit --source=dirty --ssh=dk-build --repo=. --project=dkts --target=android --json
ssh -T dk-build buildhub wait --timeout=20m JOB_ID --json
ssh -T dk-build buildhub pull JOB_ID --json
```

The installed personal skills are available as `$buildhub` in Codex and `/buildhub` in Claude Code. Their maintained source is [deploy/skills/buildhub/SKILL.md](deploy/skills/buildhub/SKILL.md).

The forced-command gate reads `SSH_ORIGINAL_COMMAND` and accepts only the documented BuildHub commands. Its socket path is fixed. Developer SSH enrollment belongs to M5, when portal access and forwarding can be verified together.

## Acceptance records

- [M0 Android feasibility](M0-核查记录.md)
- [M1 Controller and mock scheduler](M1-验收记录.md)
- [M2 InstaBox lifecycle](M2-验收记录.md)
- [M3 Source builds and artifacts](M3-验收记录.md)
- [M4 Web dashboard](M4-验收记录.md)
- [M5 Windows, Codex, Claude Code and restricted SSH](M5-本机接入验收.md)

The current deployment has one enrolled InstaBox. The `worker/hello` smoke test passed through restricted SSH after the failover update. Automated tests cover standby selection during primary downtime, persisted worker assignment after an ambiguous launch response, rate limits and retrieval from the artifact owner. Live dual-worker failover requires enrolling a standby.
