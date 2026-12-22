# 메인테이너 안내

한국어 · [English](MAINTAINING.en.md)

이 문서는 VeryForge 를 유지보수하는 방법을 정리합니다. 다국어 계층의 일관성 유지, 검사 실행, 릴리스 절단을 다룹니다. 기여 범위와 법적 책임은 [CONTRIBUTING.md](CONTRIBUTING.md)에, 사용자용 안내는 [README.ko.md](README.ko.md)에 있습니다.

핵심 원칙은 한 문장입니다. **에이전트의 벤치마크된 판단 성능을 그대로 보존하면서 사용자에게 보이는 산출물만 설정한 언어(기본 영어)로 표시합니다.** 아래 검사가 이 경계가 흐트러지지 않게 막습니다.

---

## 1. 저장소 구조 한눈에 보기

- **원문을 그대로 두는 자산**(2절). 번역하면 성능이 깨집니다.
- **코드에 고정된 출력 언어 강제.** `agent/prompt.go` 의 `langDirective()` 가 각 역할의 system 프롬프트 끝에 "사용자 노출 출력은 선택한 언어로 작성하라"는 지시를 덧붙입니다.
- **언어별로 번역하는 사용자 노출 문자열.** UI 는 `web/messages/{en,ko,zh,es,ja}.json` 에, 서버의 사용자 응답 문구는 각 Go 파일의 명명 상수에 둡니다.

---

## 2. 원문을 보존하는 자산 (번역 금지)

- **에이전트 내부 추론 프롬프트(두뇌 본문).** `agent/promptcatalog.go` 와 DB 시드 `agent_prompts` 에 있는 행동 지침 본문입니다. 원문으로 벤치마크된 동작을 유지해야 하므로 번역하면 판단에 드리프트가 생깁니다.
- **표시와 에이전트 입력을 겸하는 문자열.** 활동 타임라인에 보이면서 동시에 플래너·리포터의 입력 컨텍스트로 되먹여지는 일부 문구(작업 중단 사유, 가로채기 차단 메시지, 트래픽 증거 헬퍼 등)는 하나의 레코드가 두 용도를 겸하므로 원문을 보존합니다.
- **명령·페이로드·코드·URL·식별자·로그 원문.** 분석에 필요한 원본이므로 번역하지 않습니다.

---

## 3. 번역 대칭과 드리프트 검사

번역이나 사용자 노출 문자열을 바꾼 뒤에는 다음을 확인합니다.

### 3.1 로케일 키 대칭

`web/messages/en.json` 이 기준 키 집합입니다. 다른 로케일(`ko`·`zh`·`es`·`ja`)은 키 집합이 정확히 같아야 합니다.

```bash
cd web && npm run check:i18n
```

### 3.2 사용자 노출 출력에 중국어 누출 없음

영어·한국어·스페인어·일본어 로케일의 사용자 노출 값에는 한자가 없어야 합니다(`zh` 로케일은 의도적으로 중국어입니다).

```bash
cd web && npm run build:static
python3 -I scripts/check-web-cjk.py
```

### 3.3 탐지 지표가 소스와 여전히 일치

`detections/` 의 규칙은 소스가 실제로 내보내는 문자열(보강 프로브 User-Agent, 자가 업데이트 User-Agent, 감사 마커, 파괴적 명령 거부 목록)에 근거합니다. 지표 테스트는 각 지표가 소스 파일과 규칙 양쪽에 여전히 존재하는지 양방향으로 확인합니다.

```bash
detections/tests/indicators/run.sh
```

새 지표를 추가하면서 새 소스 파일을 고정했다면, 그 파일을 CI 워크플로의 `push`/`pull_request` 경로와 pre-commit 훅의 `files` 정규식에도 추가하십시오.

---

## 4. 빌드와 테스트로 마무리 검증

```bash
go build ./...
go vet ./...
go test ./... -count=1
cd web && npm run test -- --run && npm run check:i18n && npm run build:static && npm run check
python3 -I scripts/check-doc-links.py
```

데이터베이스 통합 테스트는 CI 에서 패키지마다 격리된 PostgreSQL 서비스로 돕니다(`ci.yml`). 로컬에서는 `VERYFORGE_PG_DSN` 을 일회용 데이터베이스로 지정하십시오.

---

## 5. 검토·검증 수칙

### 5.1 CI 상태는 저장소를 지정해서 확인합니다

```bash
gh run list -R brasalabs6/veriforge-x --workflow ci.yml --limit 5
gh run list -R brasalabs6/veriforge-x --workflow detections.yml --limit 5
```

### 5.2 문서의 외부 링크는 브라우저처럼 GET 으로 확인합니다

국내 공공·보안 기관 사이트는 HEAD 요청과 기본 `curl` User-Agent 를 거부하고, 호스트 사이를 리다이렉트합니다. 링크는 브라우저 User-Agent 로, GET 으로, 리다이렉트를 따라가며 확인합니다.

```bash
UA='Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/140.0 Safari/537.36'
for u in https://www.boho.or.kr https://www.fsec.or.kr https://www.pipc.go.kr; do
  curl -sS -L -A "$UA" -o /dev/null -w "$u -> %{http_code} %{url_effective}\n" "$u"
done
```

이 수동 절차는 `scripts/check-external-links.py` 가 자동화합니다. 결과를 OK(2xx·3xx) · RESTRICTED(401·403·405·429) · ALLOWED(`scripts/external-links-allowlist.txt` 에 기재) · DOWN(404·410·5xx·연결 오류) 로 나눕니다.

- 네트워크 없이 점검 대상만 미리 보기: `python3 -I scripts/check-external-links.py --list`
- 주기 점검(새로 깨진 링크가 있으면 비정상 종료): `python3 -I scripts/check-external-links.py --strict`

외부 링크 생존은 flaky 하므로 **머지 게이트에 넣지 않습니다**. 비차단 워크플로 [`external-links`](.github/workflows/external-links.yml) 가 매주 월요일과 수동 실행으로 `--strict` 를 돌립니다.

---

## 6. 릴리스 발행 파이프라인

버전 태그(`v*`)를 밀면 [`.github/workflows/release.yml`](.github/workflows/release.yml) 이 다섯 플랫폼용 바이너리와 멀티아키텍처 Docker 이미지를 만듭니다.

### 6.1 릴리스를 끊는 법

```bash
git tag v0.1.0
git push origin v0.1.0
```

### 6.2 파이프라인이 하는 일

- **frontend.** 프런트엔드를 정적으로 한 번 내보내고(`web/out`) `web-dist` 아티팩트로 올립니다.
- **binaries.** 다섯 대상(linux amd64·arm64, darwin amd64·arm64, windows amd64)을 교차 컴파일하고 대상마다 zip 으로 묶습니다. linux amd64 바이너리에는 `veryforge -h` 스모크 테스트를 돌립니다.
- **release.** 모든 zip 을 모아 `SHA256SUMS` 를 만들고 GitHub Release 를 생성합니다.
- **docker.** 멀티아키텍처(amd64·arm64) 이미지를 빌드해 `ghcr.io/brasalabs6/veriforge-x` 에 릴리스 태그와 `latest` 로 올립니다.

### 6.3 빌드 전제

- **프런트엔드 임베드.** binaries 잡이 `web-dist` 를 `server/webui/dist` 로 받고, `server/webui_embed.go` 의 `//go:embed all:webui/dist` 가 이를 바이너리에 임베드합니다. binaries 잡은 `VERYFORGE_SKIP_FRONTEND=1` 로 `build.sh` 를 호출합니다.
- **바이너리·패키지 경로.** `build.sh --target <os>/<arch>` 는 `dist/veryforge-<os>-<arch>/veryforge` 와 `dist/` 아래 zip 패키지를 만듭니다.
- **Docker 이미지.** binaries 잡은 linux 바이너리를 `bin-linux-<arch>` 아티팩트로 올리고, docker 잡이 이를 `dist/<arch>/veryforge` 로 받습니다. `Dockerfile` 의 `COPY dist/${TARGETARCH}/veryforge` 가 이 경로를 집습니다.

### 6.4 태그 없이 로컬에서 미리 검증하기

```bash
# 1) 프런트엔드 정적 내보내기
cd web && npm ci && npm run build:static && cd ..
# 2) binaries 잡이 아티팩트를 받는 자리에 배치
rm -rf server/webui/dist && mkdir -p server/webui/dist && cp -a web/out/. server/webui/dist/
# 3) 한 대상만 binaries 잡과 같은 환경으로 빌드
VERYFORGE_SKIP_FRONTEND=1 VERYFORGE_SKIP_NPM_CI=1 ./build.sh --target linux/amd64
# 4) 산출물 확인: dist/veryforge-linux-amd64/veryforge · dist/*.zip · dist/SHA256SUMS
```
