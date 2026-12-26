package main

import (
	"bufio"
	"context"
	"crypto/tls"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/term"
)

func main() {
	var (
		apiURL     = flag.String("api-url", "", "Cloud signaling API base URL (env: API_BASE_URL)")
		apiAppID   = flag.Int("api-app-id", 0, "Cloud API application ID (env: API_APP_ID, default: 1)")
		apiAppSN   = flag.String("api-app-sn", "", "Cloud API application serial/identifier (env: API_APP_SN)")
		apiVersion = flag.String("api-version", "", "Cloud API client version header (env: API_VERSION)")
		country    = flag.String("country", "", "Country code for API authentication (env: API_COUNTRY, default: US)")
		timezone   = flag.String("timezone", "", "Timezone header for cloud API (env: API_TIMEZONE, default: UTC)")
		certCN     = flag.String("cert-cn", "", "Common Name for provisioned MQTT mTLS CSR (env: CERT_CN, default: dlrtc-client)")
		mqttHost   = flag.String("mqtt-host", "", "Override MQTT signaling broker hostname (env: MQTT_HOST)")
		mqttPort   = flag.Int("mqtt-port", 0, "Override MQTT signaling broker port (env: MQTT_PORT, default: 8883)")
		rtspAddr   = flag.String("rtsp-addr", "", "RTSP listen address (env: RTSP_ADDR, default: 0.0.0.0:8554)")
		rtspPath   = flag.String("rtsp-path", "", "RTSP stream path (env: RTSP_PATH, default: /live)")
		deviceSN   = flag.String("device-sn", "", "Target device serial number (env: DEVICE_SN; optional, auto-selects first DLRTC camera)")
		targetMAC  = flag.String("mac", "", "Target device MAC address (env: DEVICE_MAC; optional)")
		certDir    = flag.String("cert-dir", envOr("CERT_DIR", defaultCertDir()), "Directory for cached MQTT mTLS certificates and saved env file")
		testOnly   = flag.Bool("test-only", false, "Connect, verify video RTP frames + RTSP init, then exit 0")
		saveCreds  = flag.Bool("save-creds", false, "Prompt for API URL and credentials, save to <cert-dir>/env (chmod 0600), and exit")
	)
	flag.Parse()

	loadEnvFile(filepath.Join(*certDir, "env"))

	resolvedAPIURL := firstNonEmpty(*apiURL, os.Getenv("API_BASE_URL"))
	resolvedAppID := firstPositive(*apiAppID, envInt("API_APP_ID"), 1)
	resolvedAppSN := firstNonEmpty(*apiAppSN, os.Getenv("API_APP_SN"))
	resolvedVersion := firstNonEmpty(*apiVersion, os.Getenv("API_VERSION"))
	resolvedCountry := firstNonEmpty(*country, os.Getenv("API_COUNTRY"), "US")
	resolvedTimezone := firstNonEmpty(*timezone, os.Getenv("API_TIMEZONE"), "UTC")
	resolvedCertCN := firstNonEmpty(*certCN, os.Getenv("CERT_CN"), "dlrtc-client")
	resolvedMQTTHost := firstNonEmpty(*mqttHost, os.Getenv("MQTT_HOST"))
	resolvedMQTTPort := firstPositive(*mqttPort, envInt("MQTT_PORT"), 8883)
	resolvedRTSPAddr := firstNonEmpty(*rtspAddr, os.Getenv("RTSP_ADDR"), "0.0.0.0:8554")
	resolvedRTSPPath := firstNonEmpty(*rtspPath, os.Getenv("RTSP_PATH"), "/live")
	resolvedDeviceSN := firstNonEmpty(*deviceSN, os.Getenv("DEVICE_SN"))
	resolvedMAC := firstNonEmpty(*targetMAC, os.Getenv("DEVICE_MAC"))

	email := strings.TrimSpace(os.Getenv("API_EMAIL"))
	password := os.Getenv("API_PASSWORD")

	if *saveCreds || resolvedAPIURL == "" || email == "" || password == "" {
		if !term.IsTerminal(int(os.Stdin.Fd())) {
			log.Fatalf("API_BASE_URL, API_EMAIL, and API_PASSWORD must be set when stdin is not a TTY")
		}
		reader := bufio.NewReader(os.Stdin)
		if *saveCreds || resolvedAPIURL == "" {
			if resolvedAPIURL != "" {
				fmt.Fprintf(os.Stderr, "Cloud API Base URL [%s]: ", resolvedAPIURL)
			} else {
				fmt.Fprint(os.Stderr, "Cloud API Base URL: ")
			}
			line, err := reader.ReadString('\n')
			if err != nil {
				log.Fatalf("read api url: %v", err)
			}
			if trimmed := strings.TrimSpace(line); trimmed != "" {
				resolvedAPIURL = trimmed
			}
		}
		if *saveCreds || email == "" {
			fmt.Fprint(os.Stderr, "Account Email: ")
			line, err := reader.ReadString('\n')
			if err != nil {
				log.Fatalf("read email: %v", err)
			}
			email = strings.TrimSpace(line)
		}
		if *saveCreds || password == "" {
			fmt.Fprint(os.Stderr, "Account Password (hidden): ")
			raw, err := term.ReadPassword(int(os.Stdin.Fd()))
			fmt.Fprintln(os.Stderr)
			if err != nil {
				log.Fatalf("read password: %v", err)
			}
			password = string(raw)
		}
		if *saveCreds {
			if err := os.MkdirAll(*certDir, 0700); err != nil {
				log.Fatalf("mkdir %s: %v", *certDir, err)
			}
			envPath := filepath.Join(*certDir, "env")
			var sb strings.Builder
			fmt.Fprintf(&sb, "API_BASE_URL=%s\n", resolvedAPIURL)
			fmt.Fprintf(&sb, "API_EMAIL=%s\n", email)
			fmt.Fprintf(&sb, "API_PASSWORD=%s\n", password)
			if resolvedAppSN != "" {
				fmt.Fprintf(&sb, "API_APP_SN=%s\n", resolvedAppSN)
			}
			if resolvedVersion != "" {
				fmt.Fprintf(&sb, "API_VERSION=%s\n", resolvedVersion)
			}
			if resolvedCertCN != "" && resolvedCertCN != "dlrtc-client" {
				fmt.Fprintf(&sb, "CERT_CN=%s\n", resolvedCertCN)
			}
			if err := os.WriteFile(envPath, []byte(sb.String()), 0600); err != nil {
				log.Fatalf("write %s: %v", envPath, err)
			}
			log.Printf("Saved credentials (mode 0600) to %s", envPath)
			return
		}
	}

	if resolvedAPIURL == "" {
		log.Fatalf("API base URL is required (-api-url or API_BASE_URL)")
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	api := NewAPIClient(APIClientConfig{
		BaseURL:    resolvedAPIURL,
		AppID:      resolvedAppID,
		AppSN:      resolvedAppSN,
		AppVersion: resolvedVersion,
		Country:    resolvedCountry,
		Timezone:   resolvedTimezone,
		CertCN:     resolvedCertCN,
	})
	login, err := api.Login(ctx, email, password)
	if err != nil {
		log.Fatalf("[api] login failed: %v", err)
	}
	log.Printf("[api] logged in as memberId=%d clientId=%s", login.MemberID, login.ClientID)

	devices, err := api.ListDevices(ctx)
	if err != nil {
		log.Fatalf("[api] list devices failed: %v", err)
	}
	dev, err := selectDevice(devices, resolvedDeviceSN, resolvedMAC)
	if err != nil {
		log.Fatalf("[api] %v", err)
	}
	log.Printf("[api] selected camera: %s (%s) sn=%s mac=%s online=%v p2pType=%s signaling=%s",
		dev.ProductName, dev.ProductIdentifier, dev.DeviceSn, dev.MAC, dev.Online, dev.P2pType, dev.SignalingType)

	appCfg, err := api.GetAppConfig(ctx)
	if err != nil {
		log.Fatalf("[api] app config failed: %v", err)
	}
	var host MqttHost
	useTLS := appCfg.MqttTLSEnable
	if resolvedMQTTHost != "" {
		host = MqttHost{Host: resolvedMQTTHost, Port: resolvedMQTTPort}
	} else if useTLS && len(appCfg.AppMqttsHosts) > 0 {
		host = appCfg.AppMqttsHosts[0]
	} else if len(appCfg.AppMqttHosts) > 0 {
		useTLS = false
		host = appCfg.AppMqttHosts[0]
	} else {
		log.Fatalf("[api] app config returned no MQTT signaling hosts; specify -mqtt-host / MQTT_HOST")
	}

	var tlsCfg *tls.Config
	if useTLS {
		tlsCfg, err = api.ProvisionMQTTTLS(ctx, *certDir)
		if err != nil {
			log.Fatalf("[cert] mTLS provisioning failed: %v", err)
		}
	}

	var bridge *DLRTCBridge
	var rtsp *RTSPBridge
	if !*testOnly {
		rtsp = NewRTSPBridge(resolvedRTSPAddr, resolvedRTSPPath, func() {
			if bridge != nil {
				bridge.RequestKeyframe()
			}
		})
		if err := rtsp.Start(); err != nil {
			log.Fatalf("[rtsp] start failed: %v", err)
		}
		defer rtsp.Close()
	}

	bridge = &DLRTCBridge{
		api:      api,
		device:   dev,
		rtsp:     rtsp,
		mqttHost: host,
		useTLS:   useTLS,
		tlsCfg:   tlsCfg,
		testOnly: *testOnly,
	}
	if err := bridge.ConnectMQTT(); err != nil {
		log.Fatalf("[mqtt] connect failed: %v", err)
	}
	defer bridge.CloseMQTT()

	backoff := 5 * time.Second
	for {
		start := time.Now()
		err := bridge.RunSession(ctx)
		if *testOnly {
			if err != nil {
				log.Fatalf("[dlrtc] test failed: %v", err)
			}
			return
		}
		if ctx.Err() != nil {
			log.Printf("[main] shutting down cleanly")
			return
		}
		log.Printf("[dlrtc] session ended after %s: %v", time.Since(start).Round(time.Second), err)
		if time.Since(start) > 2*time.Minute {
			backoff = 5 * time.Second
		}
		// Refresh API token if session failed (token may have expired)
		if _, lerr := api.Login(ctx, email, password); lerr != nil {
			log.Printf("[api] re-login warning: %v", lerr)
		}
		log.Printf("[dlrtc] waiting %s before reconnecting...", backoff)
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
		}
		if backoff < 60*time.Second {
			backoff *= 2
		}
	}
}

func selectDevice(devices []DeviceInfo, wantSN, wantMAC string) (DeviceInfo, error) {
	wantMAC = normalizeMAC(wantMAC)
	for _, d := range devices {
		if wantSN != "" && d.DeviceSn == wantSN {
			return d, nil
		}
		if wantMAC != "" && normalizeMAC(d.MAC) == wantMAC {
			return d, nil
		}
	}
	if wantSN != "" || wantMAC != "" {
		return DeviceInfo{}, fmt.Errorf("requested device (sn=%q mac=%q) not found among %d device(s)", wantSN, wantMAC, len(devices))
	}
	for _, d := range devices {
		if strings.EqualFold(d.P2pType, "DLRTC") {
			return d, nil
		}
	}
	return DeviceInfo{}, fmt.Errorf("no DLRTC camera found among %d device(s)", len(devices))
}

func envOr(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func envInt(k string) int {
	v := strings.TrimSpace(os.Getenv(k))
	if v == "" {
		return 0
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return 0
	}
	return n
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}

func firstPositive(vals ...int) int {
	for _, v := range vals {
		if v > 0 {
			return v
		}
	}
	return 0
}

func defaultCertDir() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return "./certs"
	}
	return filepath.Join(home, ".cache", "dlrtc-bridge")
}

func loadEnvFile(path string) {
	b, err := os.ReadFile(path)
	if err != nil {
		return
	}
	for _, line := range strings.Split(string(b), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		k = strings.TrimSpace(k)
		if os.Getenv(k) == "" {
			_ = os.Setenv(k, strings.TrimSpace(v))
		}
	}
}
