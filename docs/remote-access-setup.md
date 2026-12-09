# 외부 접속 설정 (Cloudflare Tunnel)

휴대폰으로 집 밖에서 녹화 화면을 보려면 이 PC의 웹 화면(`http://localhost:8787`)을 인터넷에 안전하게 연결해야 합니다. mySurveillance는 Cloudflare Tunnel을 씁니다.

- 공유기 포트 개방, 고정 IP, 인증서 발급이 필요 없습니다. PC에서 Cloudflare로 나가는 연결만 씁니다.
- 접속 주소는 항상 HTTPS입니다. 그래서 휴대폰 "홈 화면에 추가"(앱처럼 쓰기)도 됩니다.
- 화면과 API는 mySurveillance 비밀번호로 보호됩니다. 외부 접속을 켜려면 8자 이상 비밀번호가 필요합니다.

## 두 가지 방식

| | 임시 주소 (Quick Tunnel) | 고정 주소 (Named Tunnel) |
| --- | --- | --- |
| 주소 | `https://무작위.trycloudflare.com` | `https://cctv.내도메인` |
| 다시 켤 때 | 주소가 바뀜. QR을 다시 찍어야 함 | 주소 그대로. 홈 화면 앱을 계속 씀 |
| 필요한 것 | 없음 | Cloudflare 계정 + Cloudflare에 연결한 도메인 |
| 켜는 곳 | 설정 → 외부 접속 → **켜기** | 설정 → 외부 접속 → **고정 주소 설정 (내 도메인)** |

`cloudflared.exe`는 설치 파일에 들어 있습니다(`C:\Program Files\mySurveillance\cloudflared.exe`). 프로그램은 이 파일을 실행 파일 옆, 데이터 폴더의 `bin`, PATH 순서로 찾습니다.

## 임시 주소로 켜기

1. 설정 → **외부 접속 (휴대폰)**에 비밀번호를 넣고 **켜기**를 누릅니다.
2. 몇 초 뒤 QR 코드와 주소가 나오면 휴대폰 카메라로 QR을 찍어 엽니다.

PC를 다시 켜거나 서비스가 다시 시작되면 주소가 바뀝니다. 계속 쓰려면 고정 주소를 설정하세요.

## 고정 주소 설정

예시 값은 아래와 같습니다. 자신의 값으로 바꿔 읽으세요.

| 항목 | 예시 |
| --- | --- |
| 도메인 | `example.com` (도메인 등록 업체에서 구입한 도메인) |
| 접속 주소 | `cctv.example.com` |
| 터널 이름 | `mysurveillance` |

명령은 저장소 루트에서 실행합니다. 개발 PC에서는 `third_party\cloudflared\cloudflared.exe`를 쓰고, 설치된 PC에서는 `C:\Program Files\mySurveillance\cloudflared.exe`를 써도 됩니다.

### 1. 도메인을 Cloudflare에 연결 (처음 한 번)

1. [dash.cloudflare.com](https://dash.cloudflare.com)에 로그인하고 **도메인 추가**에서 도메인을 넣습니다. Free 플랜으로 충분합니다.
2. Cloudflare가 기존 DNS 레코드를 가져옵니다. **기존 레코드를 꼭 확인하세요.** 가져오지 못한 레코드는 등록 업체의 DNS 관리 화면을 보고 직접 추가합니다.
   - 다른 서비스(Vercel 등)를 가리키는 레코드는 **DNS only**(회색 구름)로 두면 지금처럼 동작합니다.
   - 예: `A example.com → 홈페이지 서버 IP`, `CNAME www → 홈페이지 서비스 주소`
3. Cloudflare가 알려준 네임서버 두 개(예: `chip.ns.cloudflare.com`, `harmony.ns.cloudflare.com`)를 도메인 등록 업체 관리 화면의 네임서버 설정에 넣습니다.
   - 등록 업체에서 DNSSEC를 켜 두었다면 먼저 끕니다.
4. Cloudflare에서 도메인 상태가 **Active**가 될 때까지 기다립니다. 몇 분에서 길게는 하루가 걸립니다.

### 2. cloudflared에 Cloudflare 권한 주기 (처음 한 번)

```
third_party\cloudflared\cloudflared.exe tunnel login
```

브라우저에 Cloudflare 화면이 열리면 도메인을 고르고 **Authorize**를 누릅니다. 다른 PC의 브라우저에서 승인해도 됩니다. 터미널에 나온 주소를 그 브라우저에서 열면 됩니다. 승인되면 `C:\Users\<사용자>\.cloudflared\cert.pem`이 생깁니다.

- 승인 대기는 몇 분 뒤 끝납니다. 시간이 지나면 명령을 다시 실행합니다.
- Authorize에서 오류(500)가 나면 한 번 더 누르면 됩니다.

### 3. 터널 만들고 주소 연결 (처음 한 번)

```
third_party\cloudflared\cloudflared.exe tunnel create mysurveillance
```

```
third_party\cloudflared\cloudflared.exe tunnel route dns mysurveillance cctv.example.com
```

첫 명령은 터널을 만들고, 두 번째 명령은 Cloudflare DNS에 `cctv.example.com → <터널ID>.cfargotunnel.com` CNAME 레코드를 추가합니다. 터널 자격 파일은 `C:\Users\<사용자>\.cloudflared\<터널ID>.json`에 저장됩니다.

터널이 어디로 연결할지(ingress) 따로 설정하지 않아도 됩니다. mySurveillance가 cloudflared를 실행할 때 `--url http://127.0.0.1:<포트>`로 알려줍니다.

### 4. 터널 토큰 복사

```
powershell -ExecutionPolicy Bypass -File scripts\copy-tunnel-token.ps1
```

`cloudflared tunnel token mysurveillance`로 토큰을 받아 **클립보드에만** 넣습니다. 화면에는 글자 수만 나옵니다(현재 약 180자). 다른 이름의 터널이면 끝에 이름을 붙입니다(`… copy-tunnel-token.ps1 이름`).

> 토큰은 "이 PC가 이 터널을 맡아도 된다"는 열쇠입니다. 비밀번호처럼 다루세요. 파일·메신저·문서에 붙여넣지 마세요.

### 5. mySurveillance에 저장

1. `http://localhost:8787`을 열고 로그인합니다. 업데이트 직후라면 **Ctrl+F5**로 새로고침합니다.
2. 오른쪽 위 **설정** 아이콘 → 아래로 내려 **외부 접속 (휴대폰)** → **고정 주소 설정 (내 도메인)**을 누릅니다.
3. 칸을 채우고 **고정 주소 저장**을 누릅니다.
   - 주소: `cctv.example.com`
   - 터널 토큰: Ctrl+V
   - 비밀번호 확인: 로그인 비밀번호
4. 상태가 연결됨으로 바뀌고 `https://cctv.example.com` 링크와 QR이 나오면 끝입니다.

토큰은 `C:\ProgramData\mySurveillance\config.json`(`tunnelToken`)에 저장되고 화면이나 API로는 다시 보이지 않습니다. cloudflared에는 명령줄이 아닌 환경 변수(`TUNNEL_TOKEN`)로 넘겨서, 작업 관리자 등에서 명령줄을 봐도 드러나지 않습니다.

**임시 주소로 되돌리기**를 누르면 주소와 토큰을 지우고 임시 주소 방식으로 돌아갑니다.

### 6. 휴대폰에서 앱처럼 쓰기

1. 휴대폰 브라우저로 `https://cctv.example.com`을 열고 로그인합니다.
2. iPhone은 Safari의 공유 버튼 → **홈 화면에 추가**, Android는 Chrome 메뉴 → **홈 화면에 추가**(또는 **앱 설치**)를 누릅니다.
3. 홈 화면의 CCTV 아이콘으로 열면 주소창 없이 앱처럼 열립니다. 로그인은 90일 유지됩니다.

## 확인

PC에서 PowerShell로 확인합니다.

```
(Invoke-WebRequest https://cctv.example.com/ -UseBasicParsing).StatusCode
```

- `200`: 정상. 화면이 열립니다. API(`/api/v1/status`)는 로그인 없이 401이 정상입니다.
- `530`: Cloudflare까지는 오지만 PC 쪽 터널이 연결되지 않은 상태입니다. 아래 문제 해결을 보세요.

## 문제 해결

| 증상 | 원인과 해결 |
| --- | --- |
| "고정 주소 설정" 칸이 없음 | 예전 화면이 캐시에 남음 → Ctrl+F5. 그래도 없으면 설치된 프로그램이 예전 버전이므로 새 설치 파일로 다시 설치 |
| 저장했는데 530 | `config.json`에 `tunnelHost`가 비어 있으면 저장이 안 된 것 → 5단계 다시. 들어 있다면 서비스 재시작(`services.msc` → mySurveillance → 다시 시작) 후 1분 기다림 |
| 토큰을 넣으면 "올바르지 않음" | 클립보드에 다른 내용이 들어감 → 4단계 스크립트 다시 실행 후 붙여넣기 |
| `copy-tunnel-token.ps1` 실패 | 이 PC에 `cert.pem`이 없음 → 2단계(`tunnel login`) 먼저 |
| 도메인 상태가 Active가 안 됨 | 등록 업체 네임서버가 아직 예전 값이거나 DNSSEC가 켜져 있음 |
| 홈페이지(`example.com`, `www`)가 안 열림 | 1단계에서 빠진 DNS 레코드 추가. 외부 서비스용 레코드는 DNS only |

로그는 `C:\ProgramData\mySurveillance\logs\mysurveillance.log`에 남습니다.

## 관련 파일

| 파일 | 내용 |
| --- | --- |
| `tunnel.go` | cloudflared 실행·감시·재시작(5초~5분 간격), 주소 파싱 |
| `server.go` | `GET/PUT /api/v1/tunnel`, `GET /api/v1/tunnel/qr.png` |
| `config.go` | `tunnel`, `tunnelHost`, `tunnelToken` 설정값 |
| `scripts/copy-tunnel-token.ps1` | 터널 토큰을 클립보드로 복사 |
| `installer/mysurveillance.iss` | `third_party/cloudflared/cloudflared.exe`가 있으면 설치 파일에 포함 |
