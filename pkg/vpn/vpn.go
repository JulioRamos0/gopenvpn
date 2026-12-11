package vpn

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

const (
	ProfileOpenVPN  = "openvpn"
	ProfileAWSVPN   = "awsvpn"
	samlPort        = "35001"
	awsPhase1Config = "/tmp/vpn/awsvpn-phase1.ovpn"
	awsPhase2Config = "/tmp/vpn/awsvpn-phase2.ovpn"
	awsInitCreds    = "/tmp/vpn/aws-init-creds.txt"
	awsSamlCreds    = "/tmp/vpn/aws-saml-creds.txt"
	resolvBackup    = "/tmp/vpn/resolv.conf.orig"
	acvcOpenVPNBin  = "/usr/local/bin/acvc-openvpn"
)

var (
	vpnMu         sync.Mutex
	activeProfile string
	samlServer    *http.Server
	samlCancel    context.CancelFunc
)

func getConfigPath(profileType string) string {
	if profileType == ProfileAWSVPN {
		return "/tmp/vpn/awsvpn.ovpn"
	}
	return "/tmp/vpn/servipar.ovpn"
}

func resolveAWSOpenVPNBinary() string {
	if _, err := os.Stat(acvcOpenVPNBin); err == nil {
		return acvcOpenVPNBin
	}
	return "openvpn"
}

// GetActiveProfile returns the currently active VPN profile name
func GetActiveProfile() string {
	vpnMu.Lock()
	defer vpnMu.Unlock()
	if !IsTunActive() {
		activeProfile = ""
	}
	return activeProfile
}

// InitVPN decodes the base64 profile and writes it to disk
func InitVPN(profileB64 string, profileType string) error {
	cfgPath := getConfigPath(profileType)
	if err := os.MkdirAll(filepath.Dir(cfgPath), 0755); err != nil {
		return err
	}

	data, err := base64.StdEncoding.DecodeString(strings.TrimSpace(profileB64))
	if err != nil {
		return fmt.Errorf("error decoding base64: %v", err)
	}

	if err := os.WriteFile(cfgPath, data, 0644); err != nil {
		return err
	}

	log.Printf("=== %s profile decoded and initialized ===", profileType)
	return nil
}

// StartSystemServices initializes tun and dbus
func StartSystemServices() {
	_ = os.MkdirAll("/tmp/vpn", 0755)
	if _, err := os.Stat(resolvBackup); os.IsNotExist(err) {
		if orig, err := os.ReadFile("/etc/resolv.conf"); err == nil {
			_ = os.WriteFile(resolvBackup, orig, 0644)
		}
	}

	if _, err := os.Stat("/dev/net/tun"); os.IsNotExist(err) {
		_ = exec.Command("sudo", "mkdir", "-p", "/dev/net").Run()
		_ = exec.Command("sudo", "mknod", "/dev/net/tun", "c", "10", "200").Run()
	}

	_ = exec.Command("sudo", "mkdir", "-p", "/run/dbus").Run()
	_ = exec.Command("sudo", "rm", "-f", "/run/dbus/pid").Run()
	_ = exec.Command("sudo", "dbus-uuidgen", "--ensure").Run()

	cmd := exec.Command("sudo", "dbus-daemon", "--system", "--fork")
	if err := cmd.Run(); err != nil {
		log.Println("Warning: dbus-daemon returned error:", err)
	} else {
		log.Println("DBUS daemon started successfully.")
	}
}

// IsTunActive checks if any tun interface exists, is UP and has at least one valid IP address
func IsTunActive() bool {
	interfaces, err := net.Interfaces()
	if err != nil {
		return false
	}
	for _, i := range interfaces {
		if strings.HasPrefix(i.Name, "tun") {
			if i.Flags&net.FlagUp == 0 {
				continue
			}
			addrs, err := i.Addrs()
			if err != nil || len(addrs) == 0 {
				continue
			}
			return true
		}
	}
	return false
}

// StartSession initiates the openvpn connection and checks for SSO.
// onConnected (optional) is invoked asynchronously once the TUN interface comes UP.
func StartSession(profileType string, onConnected func()) (string, string, string, error) {
	// Clean up any stale sessions first so only one VPN can be connected
	StopSession()

	cfgPath := getConfigPath(profileType)
	vpnMu.Lock()
	activeProfile = profileType
	vpnMu.Unlock()

	log.Printf("Starting OpenVPN session for profile: %s...", profileType)

	// Check if profile uses AWS auth-federate
	rawCfg, err := os.ReadFile(cfgPath)
	if err == nil && strings.Contains(string(rawCfg), "auth-federate") {
		return startAWSFederateSession(string(rawCfg), onConnected)
	}

	cmd := exec.Command("sudo", "openvpn3", "session-start", "--config", cfgPath)
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	_ = cmd.Run()

	output := out.String()
	log.Println("openvpn3 output:", output)

	monitorCtx, cancelMonitor := context.WithCancel(context.Background())
	vpnMu.Lock()
	samlCancel = cancelMonitor
	vpnMu.Unlock()

	go func() {
		for {
			select {
			case <-monitorCtx.Done():
				return
			default:
			}
			if IsTunActive() {
				break
			}
			time.Sleep(1 * time.Second)
		}
		if onConnected != nil {
			onConnected()
		}
		log.Println("tun interface detected, attaching log viewer...")
		logCmd := exec.Command("sudo", "openvpn3", "log", "--config", cfgPath)
		logCmd.Stdout = os.Stdout
		logCmd.Stderr = os.Stderr
		_ = logCmd.Run()
	}()

	re := regexp.MustCompile(`https://[^\s]+`)
	matches := re.FindStringSubmatch(output)

	if len(matches) > 0 {
		url := strings.TrimSpace(matches[0])
		log.Println("ATTENTION: SSO required. Please authorize via the webapp or access:")
		log.Println(url)
		return "auth_required", url, "", nil
	}

	if IsTunActive() {
		return "connected", "", "", nil
	}

	cancelMonitor()
	return "error", "", output, fmt.Errorf("no authentication URL or active tun interface found")
}

// StopSession disconnects the VPN and forces cleanup of processes and interfaces
func StopSession() {
	log.Println("Disconnecting VPN session(s)...")

	// Cancel any pending background monitors or SAML timeouts
	vpnMu.Lock()
	if samlCancel != nil {
		samlCancel()
		samlCancel = nil
	}
	if samlServer != nil {
		_ = samlServer.Shutdown(context.Background())
		samlServer = nil
	}
	vpnMu.Unlock()

	// 1. Try disconnecting openvpn3 with session-manage by known configs
	_ = exec.Command("sudo", "openvpn3", "session-manage", "--disconnect", "--config", getConfigPath(ProfileOpenVPN)).Run()
	_ = exec.Command("sudo", "openvpn3", "session-manage", "--disconnect", "--config", getConfigPath(ProfileAWSVPN)).Run()

	// 2. Fetch all active openvpn3 sessions via sessions-list and disconnect them
	listCmd := exec.Command("sudo", "openvpn3", "sessions-list")
	if out, err := listCmd.Output(); err == nil {
		re := regexp.MustCompile(`/net/openvpn/v3/sessions/[a-zA-Z0-9_-]+`)
		sessions := re.FindAllString(string(out), -1)
		for _, s := range sessions {
			log.Printf("Force disconnecting session path: %s\n", s)
			_ = exec.Command("sudo", "openvpn3", "session-manage", "--disconnect", "--path", s).Run()
		}
	}

	// 3. Kill any lingering openvpn3, openvpn 2.x, or acvc-openvpn processes
	_ = exec.Command("sudo", "pkill", "-f", "openvpn3.*(client|log)").Run()
	_ = exec.Command("sudo", "pkill", "-f", "acvc-openvpn").Run()
	_ = exec.Command("sudo", "pkill", "-f", "openvpn --config").Run()

	// Remove temporary SAML credentials and phase configs
	_ = os.Remove(awsInitCreds)
	_ = os.Remove(awsSamlCreds)
	_ = os.Remove(awsPhase1Config)
	_ = os.Remove(awsPhase2Config)

	// 4. Force clean any hanging tun interfaces
	if interfaces, err := net.Interfaces(); err == nil {
		for _, iface := range interfaces {
			if strings.HasPrefix(iface.Name, "tun") {
				_ = exec.Command("sudo", "ip", "link", "set", iface.Name, "down").Run()
				_ = exec.Command("sudo", "ip", "link", "delete", iface.Name).Run()
			}
		}
	} else {
		_ = exec.Command("sudo", "ip", "link", "set", "tun0", "down").Run()
		_ = exec.Command("sudo", "ip", "link", "delete", "tun0").Run()
	}

	// Restore original Docker /etc/resolv.conf if backed up
	restoreResolvConf()

	vpnMu.Lock()
	activeProfile = ""
	vpnMu.Unlock()

	log.Println("Session disconnected and cleanup complete.")
}

func applyPushedDNS(servers []string) {
	if len(servers) == 0 {
		return
	}
	var b strings.Builder
	b.WriteString("# Managed by GopenVPN (AWS VPN pushed DNS)\n")
	for _, s := range servers {
		b.WriteString("nameserver ")
		b.WriteString(s)
		b.WriteByte('\n')
	}
	b.WriteString("options timeout:2 attempts:2 ndots:0\n")

	cmd := exec.Command("sudo", "tee", "/etc/resolv.conf")
	cmd.Stdin = strings.NewReader(b.String())
	if err := cmd.Run(); err != nil {
		log.Printf("Warning: failed to update /etc/resolv.conf with pushed DNS: %v", err)
	} else {
		log.Printf("Updated /etc/resolv.conf with AWS VPN DNS servers: %v", servers)
	}
}

func restoreResolvConf() {
	orig, err := os.ReadFile(resolvBackup)
	if err != nil || len(orig) == 0 {
		return
	}
	cmd := exec.Command("sudo", "tee", "/etc/resolv.conf")
	cmd.Stdin = bytes.NewReader(orig)
	_ = cmd.Run()
}

// buildAWSConfig builds sanitized OpenVPN configs for Phase 1 (discovery) and Phase 2 (pinned remote IP).
// When pinnedIP and pinnedPort are provided (Phase 2), remote-random-hostname and original remote lines
// are replaced with the exact endpoint IP:Port that issued the SAML session ID (SID).
func buildAWSConfig(raw string, pinnedIP string, pinnedPort string) string {
	var lines []string
	for _, line := range strings.Split(raw, "\n") {
		trimmed := strings.TrimSpace(strings.TrimSuffix(line, "\r"))
		if strings.HasPrefix(trimmed, "auth-federate") ||
			strings.HasPrefix(trimmed, "auth-user-pass") ||
			strings.HasPrefix(trimmed, "auth-retry") {
			continue
		}
		if pinnedIP != "" {
			if strings.HasPrefix(trimmed, "remote-random-hostname") ||
				strings.HasPrefix(trimmed, "remote ") ||
				strings.HasPrefix(trimmed, "remote\t") {
				continue
			}
		}
		lines = append(lines, strings.TrimSuffix(line, "\r"))
	}

	if pinnedIP != "" && pinnedPort != "" {
		lines = append(lines, fmt.Sprintf("remote %s %s", pinnedIP, pinnedPort))
	}

	return strings.Join(lines, "\n") + "\n"
}

// startAWSFederateSession handles AWS Client VPN SAML (auth-federate) flow using AWS patched acvc-openvpn
func startAWSFederateSession(rawCfg string, onConnected func()) (string, string, string, error) {
	ovpnBin := resolveAWSOpenVPNBinary()
	log.Printf("Detected auth-federate in profile. Using %s SAML flow...", ovpnBin)

	phase1Cfg := buildAWSConfig(rawCfg, "", "")
	if err := os.WriteFile(awsPhase1Config, []byte(phase1Cfg), 0644); err != nil {
		return "error", "", "", err
	}

	if err := os.WriteFile(awsInitCreds, []byte("N/A\nACS::"+samlPort+"\n"), 0644); err != nil {
		return "error", "", "", err
	}

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	cmd := exec.CommandContext(ctx, "sudo", ovpnBin,
		"--config", awsPhase1Config,
		"--auth-user-pass", awsInitCreds,
		"--auth-retry", "nointeract",
		"--connect-retry-max", "1",
		"--resolv-retry", "2",
		"--disable-dco",
	)

	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		return "error", "", "", err
	}
	cmd.Stderr = cmd.Stdout

	if err := cmd.Start(); err != nil {
		return "error", "", "", err
	}

	reRemote := regexp.MustCompile(`\[AF_INET\]([0-9]+\.[0-9]+\.[0-9]+\.[0-9]+):([0-9]+)`)
	reChallenge := regexp.MustCompile(`AUTH_FAILED,CRV1:R[^:]*:([^:]+):[^:]*:(https://[^\s,]+)`)

	var outBuf bytes.Buffer
	var sid, authURL, remoteIP, remotePort string

	scanner := bufio.NewScanner(stdoutPipe)
	// Allow up to 256KB per log line
	scanner.Buffer(make([]byte, 64*1024), 256*1024)

	for scanner.Scan() {
		line := scanner.Text()
		outBuf.WriteString(line)
		outBuf.WriteByte('\n')
		log.Println("openvpn (phase1):", line)

		if m := reRemote.FindStringSubmatch(line); len(m) >= 3 {
			remoteIP = m[1]
			remotePort = m[2]
		}

		if matches := reChallenge.FindStringSubmatch(line); len(matches) >= 3 {
			sid = strings.TrimSpace(matches[1])
			authURL = strings.TrimSpace(matches[2])
			cancel() // Terminate phase 1 immediately once SID and URL are captured
			break
		}
	}
	if err := scanner.Err(); err != nil && ctx.Err() == nil {
		log.Printf("openvpn (phase1) output read error: %v", err)
	}
	_ = cmd.Wait()
	_ = os.Remove(awsInitCreds)

	if sid == "" || authURL == "" {
		return "error", "", outBuf.String(), fmt.Errorf("failed to extract SAML auth URL from AWS VPN response")
	}

	log.Printf("Captured AWS SAML challenge (SID=%s, pinned endpoint=%s:%s)", sid, remoteIP, remotePort)
	startSAMLCallbackServer(rawCfg, sid, remoteIP, remotePort, onConnected)

	log.Println("ATTENTION: AWS SAML SSO required. Please authorize via:")
	log.Println(authURL)
	return "auth_required", authURL, "", nil
}

func startSAMLCallbackServer(rawCfg string, sid string, remoteIP string, remotePort string, onConnected func()) {
	sessionCtx, sessionCancel := context.WithCancel(context.Background())

	vpnMu.Lock()
	if samlServer != nil {
		_ = samlServer.Shutdown(context.Background())
	}
	if samlCancel != nil {
		samlCancel()
	}

	mux := http.NewServeMux()
	srv := &http.Server{
		Addr:    ":" + samlPort,
		Handler: mux,
	}
	samlServer = srv
	samlCancel = sessionCancel
	vpnMu.Unlock()

	var once sync.Once

	// Auto-shutdown SAML listener if user abandons login after 5 minutes
	go func() {
		select {
		case <-sessionCtx.Done():
			return
		case <-time.After(5 * time.Minute):
			log.Println("SAML callback listener timed out after 5 minutes.")
			_ = srv.Shutdown(context.Background())
		}
	}()

	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			fmt.Fprint(w, "<h3>GopenVPN AWS SAML Listener</h3><p>Waiting for SAML POST callback from your Identity Provider...</p>")
			return
		}

		r.Body = http.MaxBytesReader(w, r.Body, 2*1024*1024)
		if err := r.ParseForm(); err != nil {
			http.Error(w, "Invalid form payload", http.StatusBadRequest)
			return
		}

		// r.FormValue returns the URL-decoded raw Base64 SAMLResponse expected by AWS Client VPN
		samlResp := strings.TrimSpace(r.FormValue("SAMLResponse"))
		// Strip any embedded CR/LF inside base64 assertion so auth-user-pass stays strictly 2 lines
		samlResp = strings.ReplaceAll(samlResp, "\r", "")
		samlResp = strings.ReplaceAll(samlResp, "\n", "")

		if samlResp == "" {
			http.Error(w, "Missing SAMLResponse", http.StatusBadRequest)
			return
		}

		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, `<html><body style="font-family:sans-serif;text-align:center;padding:40px;background:#0b0f19;color:#fff;"><h2>Authentication Successful!</h2><p>Connecting tunnel... You can close this tab and return to GopenVPN.</p></body></html>`)

		once.Do(func() {
			go connectAWSPhase2(sessionCtx, srv, rawCfg, sid, samlResp, remoteIP, remotePort, onConnected)
		})
	})

	go func() {
		log.Printf("Listening for AWS SAML callback on :%s...", samlPort)
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Printf("SAML callback server error: %v", err)
		}
	}()
}

func connectAWSPhase2(ctx context.Context, srv *http.Server, rawCfg string, sid string, samlResp string, remoteIP string, remotePort string, onConnected func()) {
	time.Sleep(300 * time.Millisecond)
	_ = srv.Shutdown(context.Background())

	phase2Cfg := buildAWSConfig(rawCfg, remoteIP, remotePort)
	if err := os.WriteFile(awsPhase2Config, []byte(phase2Cfg), 0644); err != nil {
		log.Printf("Failed to write phase 2 config: %v", err)
		return
	}

	creds := fmt.Sprintf("N/A\nCRV1::%s::%s\n", sid, samlResp)
	if err := os.WriteFile(awsSamlCreds, []byte(creds), 0600); err != nil {
		log.Printf("Failed to write SAML credentials: %v", err)
		return
	}

	ovpnBin := resolveAWSOpenVPNBinary()
	log.Printf("SAMLResponse received (%d bytes). Starting %s tunnel pinned to %s:%s...", len(samlResp), ovpnBin, remoteIP, remotePort)

	// Monitor tun interface in background to trigger onConnected (e.g., StartAllProxies) and clean up one-time SAML creds
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			default:
			}
			if IsTunActive() {
				log.Println("AWS VPN tun interface is UP and assigned an IP!")
				_ = os.Remove(awsSamlCreds)
				if onConnected != nil {
					onConnected()
				}
				return
			}
			time.Sleep(500 * time.Millisecond)
		}
	}()

	vpnCmd := exec.CommandContext(ctx, "sudo", ovpnBin,
		"--config", awsPhase2Config,
		"--auth-user-pass", awsSamlCreds,
		"--auth-nocache",
		"--disable-dco",
		"--dev", "tun0",
	)
	stdoutPipe, err := vpnCmd.StdoutPipe()
	if err != nil {
		log.Printf("Failed to attach stdout pipe for %s: %v", ovpnBin, err)
		return
	}
	vpnCmd.Stderr = vpnCmd.Stdout

	if err := vpnCmd.Start(); err != nil {
		log.Printf("Failed to start %s: %v", ovpnBin, err)
		return
	}

	reDNS := regexp.MustCompile(`dhcp-option DNS ([0-9]+\.[0-9]+\.[0-9]+\.[0-9]+)`)
	scanner := bufio.NewScanner(stdoutPipe)
	scanner.Buffer(make([]byte, 64*1024), 256*1024)
	for scanner.Scan() {
		line := scanner.Text()
		fmt.Println(line)
		if strings.Contains(line, "PUSH_REPLY") {
			matches := reDNS.FindAllStringSubmatch(line, -1)
			var dnsServers []string
			for _, m := range matches {
				if len(m) >= 2 {
					dnsServers = append(dnsServers, m[1])
				}
			}
			if len(dnsServers) > 0 {
				applyPushedDNS(dnsServers)
			}
		}
	}
	if err := scanner.Err(); err != nil && ctx.Err() == nil {
		log.Printf("openvpn (phase2) output read error: %v", err)
	}

	if err := vpnCmd.Wait(); err != nil && ctx.Err() == nil {
		log.Printf("%s exited: %v", ovpnBin, err)
	}
}
