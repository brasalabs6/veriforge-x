# Maintainer Guide

[한국어](MAINTAINING.md) · English

This document describes how to maintain VeryForge: keeping the multilingual layer consistent, running the checks, and cutting a release. Contribution scope and legal responsibility live in [CONTRIBUTING.en.md](CONTRIBUTING.en.md); user-facing guidance lives in [README.md](README.md).

The core rule is simple: **preserve the agents' benchmarked judgment performance, while rendering only the user-facing output in the selected language (English by default)**. The checks below keep that boundary from drifting.

---

## 1. Repository structure at a glance

- **Assets kept in their original language** (section 2). Translating them breaks performance.
- **Output-language enforcement fixed in code.** `langDirective()` in `agent/prompt.go` appends the instruction "write user-facing output in the selected language" to each role's system prompt.
- **User-facing strings translated for each display language.** UI strings live in `web/messages/{en,ko,zh,es,ja}.json`; server user-facing response strings live in named constants in each Go file.

---

## 2. Assets preserved in the original language (do not translate)

- **The agent's internal reasoning prompts (the "brain" body).** These are the behavioral-instruction bodies in `agent/promptcatalog.go` and the DB seed `agent_prompts`. The behavior was benchmarked in the original language, so translating it introduces drift in the agent's judgment.
- **Strings that serve both as display and as agent input.** Some text that appears on the activity timeline while also being fed back as planner/reporter input context (task-abort reasons, interception-block messages, traffic-evidence helpers, and so on) is kept in the original, because a single record serves two purposes.
- **Command, payload, code, URL, identifier, and log originals.** These are the originals needed for analysis, so they are not translated.

---

## 3. Translation-symmetry and drift checks

After changing translations or user-facing strings, verify the following.

### 3.1 Locale key symmetry

`web/messages/en.json` is the reference key set. Every other locale (`ko`, `zh`, `es`, `ja`) must have exactly the same keys.

```bash
cd web && npm run check:i18n
```

### 3.2 No Chinese leaking into user-facing output

The English, Korean, Spanish, and Japanese locales must not contain CJK characters in user-facing values (the `zh` locale is intentionally Chinese).

```bash
cd web && npm run build:static
python3 -I scripts/check-web-cjk.py
```

### 3.3 Detection indicators still match the source

The rules in `detections/` are based on strings the source actually emits (prober User-Agent, self-update User-Agent, audit marker, destructive-command deny list). The indicator test verifies bidirectionally that each indicator is still present in both the source file and the rule.

```bash
detections/tests/indicators/run.sh
```

If you add a new indicator and pin a new source file, also add that file to the CI workflow's `push`/`pull_request` paths and to the pre-commit hook's `files` regex.

---

## 4. Finishing with build and test verification

```bash
go build ./...
go vet ./...
go test ./... -count=1
cd web && npm run test -- --run && npm run check:i18n && npm run build:static && npm run check
python3 -I scripts/check-doc-links.py
```

Database integration tests run in CI with an isolated PostgreSQL service per package (`ci.yml`). Locally, set `VERYFORGE_PG_DSN` to a disposable database.

---

## 5. Review and verification rules of thumb

### 5.1 Check CI status by specifying the repository

```bash
gh run list -R brasalabs6/veriforge-x --workflow ci.yml --limit 5
gh run list -R brasalabs6/veriforge-x --workflow detections.yml --limit 5
```

### 5.2 Check external links in documents with GET, like a browser

Korean public and security agency sites reject HEAD requests and the default `curl` User-Agent, and redirect between hosts. Check links with a browser User-Agent, GET, and redirect-following.

```bash
UA='Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/140.0 Safari/537.36'
for u in https://www.boho.or.kr https://www.fsec.or.kr https://www.pipc.go.kr; do
  curl -sS -L -A "$UA" -o /dev/null -w "$u -> %{http_code} %{url_effective}\n" "$u"
done
```

This manual procedure is automated by `scripts/check-external-links.py`. It sorts results into OK (2xx/3xx) · RESTRICTED (401/403/405/429) · ALLOWED (listed in `scripts/external-links-allowlist.txt`) · DOWN (404/410/5xx/connection error).

- Preview targets without the network: `python3 -I scripts/check-external-links.py --list`
- Periodic check (exits non-zero on a newly broken link): `python3 -I scripts/check-external-links.py --strict`

External-link liveness is flaky, so it is **not a merge gate**. The non-blocking [`external-links`](.github/workflows/external-links.yml) workflow runs `--strict` every Monday and on manual dispatch.

---

## 6. The release pipeline

Pushing a version tag (`v*`) makes [`.github/workflows/release.yml`](.github/workflows/release.yml) build binaries for five platforms and a multi-architecture Docker image.

### 6.1 How to cut a release

```bash
git tag v0.1.0
git push origin v0.1.0
```

### 6.2 What the pipeline does

- **frontend.** Statically exports the frontend once (`web/out`) and uploads it as the `web-dist` artifact.
- **binaries.** Cross-compiles five targets (linux amd64/arm64, darwin amd64/arm64, windows amd64) and packages a zip per target. On the linux amd64 binary it runs a `veryforge -h` smoke test.
- **release.** Gathers all zips, generates `SHA256SUMS`, and creates a GitHub Release.
- **docker.** Builds a multi-architecture (amd64/arm64) image and pushes it to `ghcr.io/brasalabs6/veriforge-x` with the release tag and `latest`.

### 6.3 Build assumptions

- **Frontend embed.** The binaries job receives `web-dist` into `server/webui/dist`, and `//go:embed all:webui/dist` in `server/webui_embed.go` embeds it. The binaries job calls `build.sh` with `VERYFORGE_SKIP_FRONTEND=1`.
- **Binary and package paths.** `build.sh --target <os>/<arch>` produces `dist/veryforge-<os>-<arch>/veryforge` and a zip package under `dist/`.
- **Docker image.** The binaries job uploads the linux binary as `bin-linux-<arch>`; the docker job receives it as `dist/<arch>/veryforge`, picked up by `COPY dist/${TARGETARCH}/veryforge` in `Dockerfile`.

### 6.4 Verifying locally without a tag

```bash
# 1) Static frontend export
cd web && npm ci && npm run build:static && cd ..
# 2) Place it where the binaries job receives the artifact
rm -rf server/webui/dist && mkdir -p server/webui/dist && cp -a web/out/. server/webui/dist/
# 3) Build one target with the same environment as the binaries job
VERYFORGE_SKIP_FRONTEND=1 VERYFORGE_SKIP_NPM_CI=1 ./build.sh --target linux/amd64
# 4) Confirm the outputs: dist/veryforge-linux-amd64/veryforge · dist/*.zip · dist/SHA256SUMS
```
