---
name: buildhub
description: Run BuildHub remote compile checks from the current DK-Test-Studio or DK-Data-Studio checkout. Use for dirty builds, no-push Android or Linux verification, job logs, and archived BuildHub artifacts.
---

# BuildHub

Use the installed `buildhub.exe` on this Windows workstation and the restricted `dk-build` SSH alias. The alias reaches Azure, which schedules the existing InstaBox worker.

Read the current checkout's Git origin to select a project. Use `dkts` for `davidkane0526/DK-Test-Studio` and `dkds` for `davidkane0526/DK-Data-Studio`. Pick the requested target. Android and Linux are available for both projects. DKTS also supports `dkplugin`. Windows and macOS return `BLOCKED_NO_WORKER`.

Submit from the checkout root and save the ID returned by the CLI.

```powershell
ssh -T dk-build buildhub doctor --json
buildhub submit --source=dirty --ssh=dk-build --repo=. --project=dkts --target=android --json
ssh -T dk-build buildhub wait --timeout=20m JOB_ID --json
ssh -T dk-build buildhub logs JOB_ID --json
ssh -T dk-build buildhub pull JOB_ID --json
```

`dirty` packages the primary checkout's tracked files and unignored new files from disk. Deleted files stay absent. Review untracked files before submitting if the checkout contains local credentials, temporary exports or unrelated work. DKTS resolves DKDS through its pin file. Report the dependency SHA and artifact SHA-256 when present.

If the wait times out, keep the job ID and check `buildhub status` over SSH. The worker keeps running. Use `buildhub logs --offset=BYTE_OFFSET JOB_ID --json` over SSH to continue reading from a previous response's `next_offset`. When asked for a local copy, use `ssh -T dk-build buildhub pull --stdout JOB_ID ARTIFACT_NAME` and redirect or capture the binary stream without text conversion.

Report the job result as a remote build check. Formal release runs through GitHub Actions. Device and 4200A instrument verification are separate.
