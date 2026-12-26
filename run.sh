#!/bin/sh
set -eu

OPTIONS="/data/options.json"

export API_BASE_URL="$(jq -r '.api_base_url // empty' "$OPTIONS")"
export API_EMAIL="$(jq -r '.email // empty' "$OPTIONS")"
export API_PASSWORD="$(jq -r '.password // empty' "$OPTIONS")"
export API_APP_ID="$(jq -r '.api_app_id // empty' "$OPTIONS")"
export API_APP_SN="$(jq -r '.api_app_sn // empty' "$OPTIONS")"
export API_VERSION="$(jq -r '.api_version // empty' "$OPTIONS")"
export API_COUNTRY="$(jq -r '.api_country // "US"' "$OPTIONS")"
export API_TIMEZONE="$(jq -r '.timezone // "UTC"' "$OPTIONS")"
export CERT_CN="$(jq -r '.cert_cn // empty' "$OPTIONS")"
export DEVICE_MAC="$(jq -r '.device_mac // empty' "$OPTIONS")"
export DEVICE_SN="$(jq -r '.device_sn // empty' "$OPTIONS")"
export MQTT_HOST="$(jq -r '.mqtt_host // empty' "$OPTIONS")"
export MQTT_PORT="$(jq -r '.mqtt_port // empty' "$OPTIONS")"

RTSP_PORT="$(jq -r '.rtsp_port // 8554' "$OPTIONS")"
export RTSP_ADDR="0.0.0.0:${RTSP_PORT}"
export RTSP_PATH="$(jq -r '.rtsp_path // "/live"' "$OPTIONS")"
export CERT_DIR="/data/certs"

if [ -z "$API_BASE_URL" ] || [ -z "$API_EMAIL" ] || [ -z "$API_PASSWORD" ]; then
  echo "[run.sh] ERROR: api_base_url, email, and password must be configured in the app options." >&2
  exit 1
fi

exec /usr/local/bin/dlrtc-bridge
