# dlrtc-bridge

Standalone Go bridge (and optional Home Assistant local app) that connects to a DLRTC (`sharedMqtt` + WebRTC) IP camera and republishes its raw H.264 video (and supported audio) stream over local **RTSP** without transcoding.

## How It Works

1. **Cloud API authentication & device discovery:** Authenticates with the configured cloud signaling API (`API_BASE_URL`)—ideally using a dedicated secondary/shared account so primary mobile sessions are unaffected—and selects the target DLRTC device by serial number, MAC address, or first available DLRTC device.
2. **MQTT mTLS certificate provisioning:** Reads the MQTT broker host from `/member/app/config`. When TLS is enabled, generates a 2048-bit RSA keypair and CSR, provisions a client certificate via `/member/certificate/{ca,generate,confirm}`, and caches the CA/client certs locally until within 24 hours of expiry.
3. **WebRTC signaling over MQTT:** Subscribes to the member signaling topic, initializes a signaling session (`/cloud-p2p-signalling/api/v1/signal/session` with `getP2pInfo` fallback), and exchanges SDP offer/answer and trickle ICE candidates (`H264/90000`, `AAC/16000`, `Opus`, `PCMU`/`PCMA`, and `a=ice-options:trickle`) over the MQTT broker.
4. **Direct peer-to-peer media & DataChannel control:** Establishes a direct WebRTC connection with the camera (LAN host-to-host when on the same network, falling back to STUN/TURN as needed) and sends the DLRTC live-stream start command (`command: 511`) over the `command` SCTP DataChannel upon dial.
5. **Zero-transcode local RTSP rebroadcast:** Extracts H.264 SPS/PPS parameter sets, rewrites RTP sequence numbers and timestamps monotonically across session reconnects, and republishes the raw stream via `gortsplib/v5` at `rtsp://<host>:<port><path>` for downstream NVR/media consumers (e.g., Frigate, Home Assistant, ffmpeg, VLC).

## Configuration

| CLI Flag | Environment Variable | Home Assistant Option | Default | Description |
| :--- | :--- | :--- | :--- | :--- |
| `-api-url` | `API_BASE_URL` | `api_base_url` | *(required)* | Cloud signaling API base URL |
| — | `API_EMAIL` | `email` | *(required)* | Account email for cloud API login |
| — | `API_PASSWORD` | `password` | *(required)* | Account password for cloud API login |
| `-api-app-id` | `API_APP_ID` | `api_app_id` | `1` | Cloud API application ID |
| `-api-app-sn` | `API_APP_SN` | `api_app_sn` | `""` | Cloud API application serial/identifier |
| `-api-version` | `API_VERSION` | `api_version` | `""` | Cloud API client `version` header |
| `-country` | `API_COUNTRY` | `api_country` | `US` | Country code sent during login |
| `-timezone` | `API_TIMEZONE` | `timezone` | `UTC` | Timezone header sent to the cloud API |
| `-cert-cn` | `CERT_CN` | `cert_cn` | `dlrtc-client` | Common Name used in the MQTT mTLS CSR |
| `-device-sn` | `DEVICE_SN` | `device_sn` | `""` | Target device serial number (auto-selects first DLRTC device if omitted) |
| `-mac` | `DEVICE_MAC` | `device_mac` | `""` | Target device MAC address (optional) |
| `-mqtt-host` | `MQTT_HOST` | `mqtt_host` | `""` | Override MQTT signaling broker host (discovered from API config if omitted) |
| `-mqtt-port` | `MQTT_PORT` | `mqtt_port` | `8883` | Override MQTT signaling broker port |
| `-rtsp-addr` | `RTSP_ADDR` | `rtsp_port` | `0.0.0.0:8554` | Local RTSP server listen address |
| `-rtsp-path` | `RTSP_PATH` | `rtsp_path` | `/live` | Local RTSP stream path |
| `-cert-dir` | `CERT_DIR` | `/data/certs` | `~/.cache/dlrtc-bridge` | Directory for cached mTLS certificates and saved `env` file |
| `-test-only` | — | — | `false` | Verify incoming video RTP packets and exit `0` |
| `-save-creds` | — | — | `false` | Interactively prompt for API URL/credentials and save to `<cert-dir>/env` (`0600`) |

## Standalone CLI Usage

```bash
CGO_ENABLED=0 go build -o dlrtc-bridge .

# Interactive credential setup (saves to ~/.cache/dlrtc-bridge/env with mode 0600)
./dlrtc-bridge -save-creds

# Verify live H.264 video RTP reception and exit
./dlrtc-bridge -test-only

# Run the local RTSP bridge
./dlrtc-bridge -rtsp-addr 0.0.0.0:8554 -rtsp-path /live
```

## Home Assistant Local App Deployment

Copy this repository (excluding compiled binaries and secrets) to `/local_apps/dlrtc_bridge/` on Home Assistant OS, then install:

```bash
ha store reload
ha apps install local_dlrtc_bridge
```

Configure `api_base_url`, `email`, `password`, and any required API/device options in **Settings → Apps → DLRTC Bridge → Configuration**, enable **Start on boot** and **Watchdog**, and start the app.
