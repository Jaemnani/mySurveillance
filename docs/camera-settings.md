# 카메라 설정 기록 (imou / Dahua)

mySurveillance에 연결한 imou 카메라 4대의 정보와, 카메라 자체에서 바꾼 설정을 날짜순으로 적은 문서입니다. 카메라를 초기화하거나 교체하거나 펌웨어를 올린 뒤에는 이 문서를 보고 같은 설정을 다시 적용하세요.

> 저장소가 공개되어 있습니다. 이 문서에 카메라 IP, 비밀번호, 일련번호, 카메라 화면 캡처를 넣지 마세요. 카메라 주소와 계정은 `C:\ProgramData\mySurveillance\config.json`에만 있습니다.

## 카메라 목록

설정 화면의 카메라 순서(1~4) 기준입니다.

| # | 이름 | 모델 | 종류 | 펌웨어 | 메인 스트림 | 보조 스트림 |
| --- | --- | --- | --- | --- | --- | --- |
| 1 | 내부1 | IPC-GS7E-5M0WE | PTZ (좌우·상하, 줌 없음) | 2.800 (2023) | HEVC | H.264 640×360 15fps |
| 2 | 내부2 | IPC-GS7E-5M0WE | PTZ (좌우·상하, 줌 없음) | 2.810 (2025) | HEVC | H.264 640×360 15fps |
| 3 | 입구 | IPC-F22A | 고정형 | | H.264 | H.264 640×360 30fps |
| 4 | 불릿1 | IPC-F22-D | 고정형 불릿 | | H.264 | H.264 640×360 15fps |

- 4대 모두 ONVIF PTZ 서비스를 응답합니다. 고정형도 응답하므로 PTZ 여부는 서비스 유무로 판단할 수 없습니다.
- 내부1은 예전 펌웨어라 ONVIF에 이동 범위(Absolute/Relative 공간)를 알리지 않습니다. 그래서 고정형과 응답이 똑같습니다. mySurveillance는 "같은 모델의 다른 카메라가 PTZ면 PTZ로 본다"는 규칙으로 내부1을 PTZ로 인식합니다(`ptz.go`).
- 불릿1은 가끔 깨진 H.264를 보냅니다(`non-existing PPS 127 referenced`). 카메라 쪽 문제이며, 웹 화면이 자동으로 건너뜁니다.
- 4대 모두 자동 재부팅(`AutoMaintain.AutoRebootEnable`)이 꺼져 있습니다(2026-12-20 확인).

## 카메라에 접속하는 방법

| 경로 | 포트 | 상태 | 용도 |
| --- | --- | --- | --- |
| RTSP | 554 | 사용 | 녹화·실시간 영상 |
| ONVIF | 80 | 사용 | 인코더 설정, PTZ, 시간 표시(OSD) 읽기 |
| Dahua HTTP CGI (`/cgi-bin/configManager.cgi`) | 80 | **꺼져 있음** | imou 가정용 펌웨어는 응답하지 않음(시간 초과) |
| Dahua DVRIP | 37777 | 사용 | ONVIF에 없는 설정(로고 표시, 재부팅 등) |

계정은 RTSP 주소에 들어 있는 것과 같습니다(카메라 본체 비밀번호).

### DVRIP(37777) 사용법

imou 카메라의 37777 포트는 JSON 헤더를 쓰는 DHIP가 아니라 예전 바이너리 DVRIP 형식으로만 응답합니다. DHIP 헤더(`20000000 44484950 ...`)로 보내면 응답이 없습니다. 로그인 형식은 공개 도구 [mcw0/DahuaConsole](https://github.com/mcw0/DahuaConsole)의 `net.py`(`dahua_dvrip_login`)과 같습니다.

모든 패킷은 32바이트 헤더 + 본문입니다. 정수는 별도 표시가 없으면 little-endian입니다.

1. **Realm·Random 요청**
   - 보냄: `a0010000` + 0x00 20바이트 + `050201010000a1aa` (32바이트, 본문 없음)
   - 받음: 헤더 + `Realm:Login to <일련번호>\r\nRandom:<숫자>\r\n\r\n`
2. **로그인**
   - `gen2 = MD5(user + ":" + realm + ":" + password)` (16진수 대문자)
   - `gen1 = Dahua 8글자 해시(password)`: password의 MD5 16바이트를 2바이트씩 더해 `% 62` 한 값을 `0-9A-Za-z`로 바꾼 8글자
   - 본문 = `user + "&&" + MD5(user:random:gen2) + MD5(user:random:gen1)` (두 MD5 모두 16진수 대문자)
   - 보냄: `a0050000` + 본문 길이(4바이트) + 0x00 16바이트 + `050200080000a1aa` + 본문
   - 받음: 헤더 `[8:10]`이 `0008`이면 성공, `0100`이면 비밀번호 틀림, `0104`면 계정 잠김. 세션 번호는 헤더 `[16:20]`.
   - 로그인을 여러 번 틀리면 계정이 잠겨 녹화(RTSP)까지 막힐 수 있습니다. 실패하면 바로 멈추세요.
3. **JSON-RPC 호출**
   - 헤더: `f6000000` + 본문 길이 + 요청 id + 0 + 본문 길이 + 0 + 세션 + 0 (각 4바이트)
   - 본문: `{"method": ..., "params": ..., "id": <요청 id>, "session": <세션>}`
   - 응답: 같은 형식의 헤더(본문 길이는 `[4:8]`) + JSON. 여러 패킷으로 나뉘어 올 수 있습니다.

확인된 메서드:

| 메서드 | 용도 |
| --- | --- |
| `configManager.getMemberNames` (`{"name": ""}`) | 설정 이름 목록 (78개) |
| `configManager.getConfig` (`{"name": "VideoWidget"}`) | 설정 읽기 |
| `configManager.setConfig` (`{"name": ..., "table": ..., "options": []}`) | 설정 쓰기. `table`은 getConfig로 읽은 값 전체를 고쳐서 보냄 |
| `magicBox.getProductDefinition` | 펌웨어가 정한 기능 정의(읽기 전용) |
| `magicBox.reboot` | 재부팅 (약 20초 뒤 RTSP 복구, 녹화가 그동안 끊김) |

`configManager.getConfig`로 `All`을 요청하면 실패합니다. 설정은 이름별로 읽어야 합니다.

## 바꾼 설정

| 날짜 | 카메라 | 항목 | 이전 → 이후 | 방법 |
| --- | --- | --- | --- | --- |
| 2026-12-10 | 4대 모두 | 보조 스트림 키프레임 간격(GOP) | 60 → 프레임레이트와 같게 (15fps는 15, 입구 30fps는 30). 즉 4초(입구 2초) → 1초 | ONVIF `SetVideoEncoderConfiguration` (`VideoEncoder001`, `GovLength`만 변경) |
| 2026-12-19 | 4대 모두 | 보조 스트림 해상도 | 640×480(4:3) → 640×360(16:9) | ONVIF `SetVideoEncoderConfiguration` (`VideoEncoder001`, `Width`/`Height`만 변경) |
| 2026-12-20 | 불릿1 | 오른쪽 아래 `imou` 로고 | 켜짐 → 꺼짐 (`VideoWidget[0].CommonOsdEnable` `true` → `false`) | DVRIP `configManager.setConfig` |

### 보조 스트림 (GOP·해상도)

- 이유: 웹 화면 여러 칸 보기와 움직임 분석은 보조 스트림을 씁니다. GOP가 4초면 실시간 화면이 처음 뜨거나 건너뛸 때 최대 4초를 기다려야 해서 1초로 줄였습니다. 카메라가 16:9 화면을 640×480에 눌러 담아 보내 화면이 찌그러졌기 때문에 640×360으로 바꿨습니다.
- 바꾼 뒤에는 mySurveillance 서비스를 다시 시작해야 합니다. 움직임 분석 ffmpeg가 예전 해상도 정보를 계속 붙여 내보내 화면이 늘어나 보입니다.
- 메인 스트림은 바꾸지 않았습니다. 내부1·내부2의 메인 스트림은 HEVC인데 ONVIF Media1은 H.264로 보고합니다. 그 값 그대로 Media1로 메인 스트림을 쓰면 코덱이 바뀔 수 있으니 Media1로 메인 스트림을 설정하지 마세요.

### 로고 (`imou` 글자)

- 영상 오른쪽 아래의 `imou` 글자는 `VideoWidget[0].CommonOsdEnable`입니다. 4대 모두 기본값은 `true`입니다.
- ONVIF `GetOSDs`에는 날짜·시간 표시만 나오고 로고는 없습니다. ONVIF로는 끌 수 없습니다.
- `magicBox.getProductDefinition`에 `ForceCommonOsd: 1`이 있습니다. 펌웨어가 부팅할 때 로고를 강제로 다시 그린다는 뜻으로 보입니다.
- 관련 없는 항목:
  - `ChannelTitle`(채널 이름): 이름이 비어 있고 영상에 넣지 않음
  - `VideoWaterMark`(`DigitalCCTV`): 눈에 보이지 않는 위변조 방지 표시
  - 제품 정의의 `ShowLogo: false`: 다른 기능

**재부팅하면 로고가 다시 나옵니다 (2026-12-20 불릿1에서 확인).**

| 단계 | 설정값 | 영상의 로고 |
| --- | --- | --- |
| `false`로 바꿈 | `false` | 사라짐 (메인·보조 스트림 모두) |
| 카메라 재부팅 | `false` 그대로 | **다시 나옴** |
| `false`를 다시 보냄 | `false` | 그대로 나옴 (값이 같아 아무 일도 없음) |
| `true`로 바꾼 뒤 `false`로 바꿈 | `false` | 사라짐 |

즉 설정은 저장되지만 부팅할 때마다 로고가 다시 그려집니다. 정전, 펌웨어 업데이트, 수동 재부팅 뒤에는 **`true` → `false` 순서로 두 번 보내야** 다시 꺼집니다.

로고를 끄는 절차:

1. DVRIP로 로그인합니다.
2. `configManager.getConfig {"name": "VideoWidget"}`로 현재 `table`을 읽어 따로 저장합니다(되돌릴 때 씀).
3. `table[0].CommonOsdEnable`만 `true`로 바꿔 `configManager.setConfig`로 보냅니다.
4. 같은 방법으로 `false`를 보냅니다.
5. 다시 읽어 `false`인지 확인하고, RTSP에서 한 프레임을 받아 오른쪽 아래를 봅니다.

되돌리기: 3번에서 `true`만 보내면 로고가 다시 나옵니다.

현재 상태: 불릿1만 꺼져 있습니다. 내부1, 내부2, 입구는 켜져 있습니다.
