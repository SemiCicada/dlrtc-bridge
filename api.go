package main

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

type APIClientConfig struct {
	BaseURL    string
	AppID      int
	AppSN      string
	AppVersion string
	Country    string
	Timezone   string
	CertCN     string
}

type APIClient struct {
	httpClient *http.Client
	cfg        APIClientConfig
	token      string
	memberID   int64
	clientID   string
}

func NewAPIClient(cfg APIClientConfig) *APIClient {
	cfg.BaseURL = strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	if cfg.AppID <= 0 {
		cfg.AppID = 1
	}
	if cfg.Country == "" {
		cfg.Country = "US"
	}
	if cfg.Timezone == "" {
		cfg.Timezone = "UTC"
	}
	if cfg.CertCN == "" {
		cfg.CertCN = "dlrtc-client"
	}
	return &APIClient{
		httpClient: &http.Client{Timeout: 20 * time.Second},
		cfg:        cfg,
	}
}

type apiEnvelope struct {
	Code int             `json:"code"`
	Msg  string          `json:"msg"`
	Data json.RawMessage `json:"data"`
}

func (c *APIClient) setHeaders(req *http.Request) {
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("source", "ANDROID")
	req.Header.Set("language", "EN")
	req.Header.Set("timezone", c.cfg.Timezone)
	if c.cfg.AppVersion != "" {
		req.Header.Set("version", c.cfg.AppVersion)
	}
	if c.token != "" {
		req.Header.Set("token", c.token)
	}
}

func (c *APIClient) get(ctx context.Context, path string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.cfg.BaseURL+path, nil)
	if err != nil {
		return err
	}
	c.setHeaders(req)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	respBytes, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("GET %s HTTP %d: %s", path, resp.StatusCode, string(respBytes))
	}

	var env apiEnvelope
	if err := json.Unmarshal(respBytes, &env); err != nil {
		return fmt.Errorf("GET %s decode envelope: %w (raw=%s)", path, err, string(respBytes))
	}
	if env.Code != 0 {
		return fmt.Errorf("GET %s API error code=%d msg=%s", path, env.Code, env.Msg)
	}
	if out != nil && len(env.Data) > 0 && string(env.Data) != "null" {
		if err := json.Unmarshal(env.Data, out); err != nil {
			return fmt.Errorf("GET %s decode data: %w", path, err)
		}
	}
	return nil
}

func (c *APIClient) post(ctx context.Context, path string, body any, out any) error {
	if body == nil {
		body = map[string]any{}
	}
	raw, err := json.Marshal(body)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.cfg.BaseURL+path, bytes.NewReader(raw))
	if err != nil {
		return err
	}
	c.setHeaders(req)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	respBytes, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("POST %s HTTP %d: %s", path, resp.StatusCode, string(respBytes))
	}

	var env apiEnvelope
	if err := json.Unmarshal(respBytes, &env); err != nil {
		return fmt.Errorf("POST %s decode envelope: %w (raw=%s)", path, err, string(respBytes))
	}
	if env.Code != 0 {
		return fmt.Errorf("POST %s API error code=%d msg=%s", path, env.Code, env.Msg)
	}
	if out != nil && len(env.Data) > 0 && string(env.Data) != "null" {
		if err := json.Unmarshal(env.Data, out); err != nil {
			return fmt.Errorf("POST %s decode data: %w", path, err)
		}
	}
	return nil
}

type LoginData struct {
	Token    string `json:"token"`
	MemberID int64  `json:"memberId"`
	ClientID string `json:"clientId"`
}

func (c *APIClient) Login(ctx context.Context, email, password string) (*LoginData, error) {
	sum := md5.Sum([]byte(password))
	payload := map[string]any{
		"appId":              c.cfg.AppID,
		"appSn":              c.cfg.AppSN,
		"country":            c.cfg.Country,
		"email":              email,
		"password":           hex.EncodeToString(sum[:]),
		"phoneBrand":         "",
		"phoneSystemVersion": "",
		"timezone":           c.cfg.Timezone,
		"thirdId":            nil,
		"type":               nil,
	}
	var data LoginData
	if err := c.post(ctx, "/member/auth/login", payload, &data); err != nil {
		return nil, err
	}
	if data.Token == "" {
		return nil, fmt.Errorf("login returned empty token")
	}
	c.token = data.Token
	c.memberID = data.MemberID
	c.clientID = data.ClientID
	if c.clientID == "" {
		c.clientID = fmt.Sprintf("APP_%d", c.memberID)
	}
	return &data, nil
}

type DeviceInfo struct {
	DeviceSn          string `json:"deviceSn"`
	ProductIdentifier string `json:"productIdentifier"`
	ProductName       string `json:"productName"`
	Name              string `json:"name"`
	MAC               string `json:"mac"`
	Online            bool   `json:"online"`
	P2pType           string `json:"p2pType"`
	SignalingType     string `json:"signalingType"`
}

func (c *APIClient) ListDevices(ctx context.Context) ([]DeviceInfo, error) {
	var list []DeviceInfo
	if err := c.post(ctx, "/device/device/list", map[string]any{}, &list); err != nil {
		return nil, err
	}
	return list, nil
}

type MqttHost struct {
	Host string `json:"host"`
	Port int    `json:"port"`
}

type AppConfig struct {
	AppMqttHosts  []MqttHost `json:"appMqttHosts"`
	AppMqttsHosts []MqttHost `json:"appMqttsHosts"`
	MqttTLSEnable bool       `json:"mqttTlsEnable"`
}

func (c *APIClient) GetAppConfig(ctx context.Context) (*AppConfig, error) {
	var cfg AppConfig
	if err := c.post(ctx, "/member/app/config", map[string]any{}, &cfg); err != nil {
		return nil, err
	}
	return &cfg, nil
}

type DlrtcConfig struct {
	Region             string   `json:"region"`
	StunServers        []string `json:"stunServers"`
	TurnServers        []string `json:"turnServers"`
	TurnUsername       string   `json:"turnUsername"`
	TurnCredential     string   `json:"turnCredential"`
	TurnIssuedAt       int64    `json:"turnIssuedAt"`
	TurnExpiresAt      int64    `json:"turnExpiresAt"`
	IceConnectTime     int      `json:"iceConnectTime"`
	IsRelayOnlyApp     int      `json:"isRelayOnlyApp"`
	IsRelayOnlyDevice  int      `json:"isRelayOnlyDevice"`
	AppRelayTransports []string `json:"appRelayTransports"`
	AudioCodec         int      `json:"audioCodec"`
}

type P2pInfo struct {
	P2pType       string      `json:"p2pType"`
	SignalingType string      `json:"signalingType"`
	DlrtcConfig   DlrtcConfig `json:"dlrtcConfig"`
}

func (c *APIClient) GetP2pInfo(ctx context.Context, deviceSn string) (*P2pInfo, error) {
	var info P2pInfo
	if err := c.post(ctx, "/device/device/getP2pInfo", map[string]any{
		"id":       deviceSn,
		"deviceSn": deviceSn,
	}, &info); err != nil {
		return nil, err
	}
	return &info, nil
}

type SignalSessionInfo struct {
	SessionID          string   `json:"sessionId"`
	DeviceSn           string   `json:"deviceSn"`
	Status             string   `json:"status"`
	StunServers        []string `json:"stunServers"`
	TurnServers        []string `json:"turnServers"`
	TurnUsername       string   `json:"turnUsername"`
	TurnCredential     string   `json:"turnCredential"`
	IceTransportPolicy string   `json:"iceTransportPolicy"`
	IceConnectTime     int      `json:"iceConnectTime"`
}

func (c *APIClient) CreateSignalSession(ctx context.Context, deviceSn, sessionID string) (*SignalSessionInfo, map[string]any, error) {
	var raw map[string]any
	if err := c.post(ctx, "/cloud-p2p-signalling/api/v1/signal/session", map[string]any{
		"deviceSn":  deviceSn,
		"sessionId": sessionID,
	}, &raw); err != nil {
		return nil, nil, err
	}
	b, _ := json.Marshal(raw)
	var info SignalSessionInfo
	_ = json.Unmarshal(b, &info)
	return &info, raw, nil
}

// ProvisionMQTTTLS loads cached mTLS certificates from certDir or provisions fresh ones via the cloud CA API.
func (c *APIClient) ProvisionMQTTTLS(ctx context.Context, certDir string) (*tls.Config, error) {
	if err := os.MkdirAll(certDir, 0700); err != nil {
		return nil, err
	}
	prefix := strconv.FormatInt(c.memberID, 10)
	caPath := filepath.Join(certDir, "ca.crt")
	crtPath := filepath.Join(certDir, prefix+"_client.crt")
	keyPath := filepath.Join(certDir, prefix+"_client.key")

	if tlsCfg, ok := tryLoadCachedTLS(caPath, crtPath, keyPath); ok {
		log.Printf("[cert] using cached mTLS certificate from %s", certDir)
		return tlsCfg, nil
	}

	log.Printf("[cert] provisioning new MQTT mTLS certificate for memberId=%d", c.memberID)

	// 1. Fetch CA certificate
	var caResp struct {
		CaCertificate string `json:"caCertificate"`
	}
	if err := c.get(ctx, "/member/certificate/ca", &caResp); err != nil {
		return nil, fmt.Errorf("fetch CA cert: %w", err)
	}
	if caResp.CaCertificate == "" {
		return nil, fmt.Errorf("empty caCertificate from /member/certificate/ca")
	}

	// 2. Generate 2048-bit RSA key and CSR (CN=<certCN>, SERIALNUMBER=<memberId>)
	privKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		return nil, fmt.Errorf("generate RSA key: %w", err)
	}
	csrTemplate := &x509.CertificateRequest{
		Subject: pkix.Name{
			CommonName:   c.cfg.CertCN,
			SerialNumber: prefix,
		},
		SignatureAlgorithm: x509.SHA256WithRSA,
	}
	csrDER, err := x509.CreateCertificateRequest(rand.Reader, csrTemplate, privKey)
	if err != nil {
		return nil, fmt.Errorf("create CSR: %w", err)
	}
	csrPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: csrDER})

	// 3. Submit CSR for signing
	var certResp struct {
		Certificate  string `json:"certificate"`
		SerialNumber string `json:"serialNumber"`
	}
	if err := c.post(ctx, "/member/certificate/generate", map[string]any{
		"csr": string(csrPEM),
	}, &certResp); err != nil {
		return nil, fmt.Errorf("generate client cert: %w", err)
	}
	if certResp.Certificate == "" {
		return nil, fmt.Errorf("empty certificate from /member/certificate/generate")
	}

	// 4. Confirm certificate serial number (best-effort)
	if certResp.SerialNumber != "" {
		if err := c.post(ctx, "/member/certificate/confirm", map[string]any{
			"serialNumber": certResp.SerialNumber,
		}, nil); err != nil {
			log.Printf("[cert] warning: /member/certificate/confirm failed: %v", err)
		}
	}

	keyPEM := pem.EncodeToMemory(&pem.Block{
		Type:  "RSA PRIVATE KEY",
		Bytes: x509.MarshalPKCS1PrivateKey(privKey),
	})

	if err := os.WriteFile(caPath, []byte(caResp.CaCertificate), 0600); err != nil {
		return nil, err
	}
	if err := os.WriteFile(crtPath, []byte(certResp.Certificate), 0600); err != nil {
		return nil, err
	}
	if err := os.WriteFile(keyPath, keyPEM, 0600); err != nil {
		return nil, err
	}
	log.Printf("[cert] provisioned and cached mTLS certs in %s", certDir)

	tlsCfg, ok := tryLoadCachedTLS(caPath, crtPath, keyPath)
	if !ok {
		return nil, fmt.Errorf("failed to parse newly provisioned mTLS certs")
	}
	return tlsCfg, nil
}

func tryLoadCachedTLS(caPath, crtPath, keyPath string) (*tls.Config, bool) {
	caPEM, err := os.ReadFile(caPath)
	if err != nil {
		return nil, false
	}
	crtPEM, err := os.ReadFile(crtPath)
	if err != nil {
		return nil, false
	}
	keyPEM, err := os.ReadFile(keyPath)
	if err != nil {
		return nil, false
	}

	cert, err := tls.X509KeyPair(crtPEM, keyPEM)
	if err != nil {
		return nil, false
	}
	leaf, err := x509.ParseCertificate(cert.Certificate[0])
	if err != nil {
		return nil, false
	}
	// Refresh if expiring within 24 hours
	if time.Until(leaf.NotAfter) < 24*time.Hour {
		return nil, false
	}

	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(caPEM) {
		return nil, false
	}

	return &tls.Config{
		RootCAs:      pool,
		Certificates: []tls.Certificate{cert},
		MinVersion:   tls.VersionTLS12,
	}, true
}

func normalizeMAC(m string) string {
	return strings.ToUpper(strings.TrimSpace(m))
}
