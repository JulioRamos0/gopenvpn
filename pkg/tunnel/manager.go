package tunnel

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// ActiveTunnel tracks the state of a running tunnel process.
type ActiveTunnel struct {
	Cancel context.CancelFunc
	Status string // "connecting", "connected", "error"
}

var (
	activeTunnels = make(map[string]*ActiveTunnel)
	managerMu     sync.RWMutex
)

// GetStatus returns the memory status of a tunnel. If not running, returns "stopped".
func GetStatus(id string) string {
	managerMu.RLock()
	defer managerMu.RUnlock()

	if t, exists := activeTunnels[id]; exists {
		return t.Status
	}
	return "stopped"
}

// setStatus updates the memory status of a tunnel, creating an entry if needed.
func setStatus(id, status string) {
	managerMu.Lock()
	defer managerMu.Unlock()
	if t, exists := activeTunnels[id]; exists {
		t.Status = status
	} else {
		activeTunnels[id] = &ActiveTunnel{
			Status: status,
		}
	}
}

// StartTunnel provisions necessary files and launches the tunnel process.
func StartTunnel(t Tunnel) error {
	// If it's an AWS SSM tunnel using SSO, check if authenticated first
	if t.Type == TypeAWSSSM && t.IsSSO {
		profile := strings.TrimSpace(t.AWSProfile)
		if profile == "" {
			profile = "default"
		}
		if err := EnsureAWSConfig(t); err != nil {
			return fmt.Errorf("failed to prepare AWS SSO config: %v", err)
		}
		if !CheckSSOAuthenticatedForTunnel(t) {
			setStatus(t.ID, "needs_login")
			return fmt.Errorf("%w for profile '%s'", ErrSSORequired, profile)
		}
	}

	managerMu.Lock()
	defer managerMu.Unlock()

	if active, exists := activeTunnels[t.ID]; exists {
		if active.Status == "connecting" || active.Status == "connected" {
			return fmt.Errorf("tunnel %s is already running", t.ID)
		}
		// Clean up previous context if it ended in error/stopped
		if active.Cancel != nil {
			active.Cancel()
		}
	}

	ctx, cancel := context.WithCancel(context.Background())
	activeTunnels[t.ID] = &ActiveTunnel{
		Cancel: cancel,
		Status: "connecting",
	}

	go runTunnel(ctx, t)
	return nil
}

// StopTunnel cancels the context of a running tunnel, effectively killing the process.
func StopTunnel(id string) error {
	managerMu.Lock()
	defer managerMu.Unlock()

	if active, exists := activeTunnels[id]; exists {
		active.Cancel()
		delete(activeTunnels, id)
		return nil
	}
	return fmt.Errorf("tunnel not running")
}

// runTunnel handles the actual OS execution and blocking.
func runTunnel(ctx context.Context, t Tunnel) {
	var cmd *exec.Cmd

	switch t.Type {
	case TypeAWSSSM:
		profile := "default"
		if t.AWSProfile != "" {
			profile = t.AWSProfile
		}

		// Ensure AWS configuration is up-to-date
		if err := EnsureAWSConfig(t); err != nil {
			log.Printf("[Tunnel %s] Error preparing AWS config: %v", t.ID, err)
			setStatus(t.ID, fmt.Sprintf("error: aws config: %v", err))
			return
		}

		target := strings.TrimSpace(t.Target)
		if target == "" {
			var err error
			target, err = resolveAWSTarget(ctx, t.TargetTags, profile)
			if err != nil {
				log.Printf("[Tunnel %s] %v", t.ID, err)
				if t.IsSSO && IsAWSSSOError(err.Error()) {
					_, _ = InvalidateAndRestartSSO(t, err.Error())
					return
				}
				setStatus(t.ID, fmt.Sprintf("error: target resolution: %v", err))
				return
			}
		}
		log.Printf("[Tunnel %s] Using AWS EC2 Instance %s for tunnel %s", t.ID, target, t.Name)

		ssmPort, err := getFreePort()
		if err != nil {
			setStatus(t.ID, fmt.Sprintf("error allocating ephemeral port: %v", err))
			return
		}

		params := fmt.Sprintf("host=%s,portNumber=%d,localPortNumber=%d", t.RemoteHost, t.RemotePort, ssmPort)
		cmd = exec.CommandContext(ctx, "aws", "ssm", "start-session",
			"--profile", profile,
			"--target", target,
			"--document-name", "AWS-StartPortForwardingSessionToRemoteHost",
			"--parameters", params,
		)

		// Bind 0.0.0.0:<LocalPort> up-front so any port conflict is reported immediately
		listener, err := net.Listen("tcp", fmt.Sprintf("0.0.0.0:%d", t.LocalPort))
		if err != nil {
			log.Printf("[Tunnel %s] Error listening on 0.0.0.0:%d: %v", t.ID, t.LocalPort, err)
			setStatus(t.ID, fmt.Sprintf("error: port %d unavailable: %v", t.LocalPort, err))
			return
		}
		go serveTCPForward(ctx, listener, fmt.Sprintf("127.0.0.1:%d", ssmPort))

		// Mark connected once session-manager-plugin opens 127.0.0.1:<ssmPort>
		go func() {
			ssmAddr := fmt.Sprintf("127.0.0.1:%d", ssmPort)
			for {
				select {
				case <-ctx.Done():
					return
				case <-time.After(400 * time.Millisecond):
					conn, dialErr := net.DialTimeout("tcp", ssmAddr, 300*time.Millisecond)
					if dialErr == nil {
						_ = conn.Close()
						log.Printf("[Tunnel %s] Local port %d is now active -> %s:%d", t.ID, t.LocalPort, t.RemoteHost, t.RemotePort)
						setStatus(t.ID, "connected")
						return
					}
				}
			}
		}()

	case TypeSSH:
		args := []string{
			"-o", "StrictHostKeyChecking=accept-new",
			"-o", "BatchMode=yes",
			"-N", "-L",
			fmt.Sprintf("0.0.0.0:%d:%s:%d", t.LocalPort, t.RemoteHost, t.RemotePort),
		}

		keyPath, err := prepareSSHKey(t.SSHKeyFile)
		if err != nil {
			setStatus(t.ID, fmt.Sprintf("error: %v", err))
			return
		}
		if keyPath != "" {
			defer os.Remove(keyPath)
			args = append(args, "-i", keyPath)
		}

		args = append(args, fmt.Sprintf("%s@%s", t.JumpUser, t.JumpHost))
		cmd = exec.CommandContext(ctx, "ssh", args...)
	default:
		setStatus(t.ID, "error: unknown tunnel type")
		return
	}

	var stderrBuf bytes.Buffer
	cmd.Stdout = os.Stdout
	cmd.Stderr = io.MultiWriter(os.Stderr, &stderrBuf)

	log.Printf("[Tunnel %s] Starting %s tunnel to %s:%d (local port %d)...", t.ID, t.Type, t.RemoteHost, t.RemotePort, t.LocalPort)
	if t.Type == TypeSSH {
		setStatus(t.ID, "connected")
	}

	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			// context canceled, stopped cleanly
			log.Printf("[Tunnel %s] Stopped cleanly", t.ID)
			return
		}
		errMsg := strings.TrimSpace(stderrBuf.String())
		combinedErr := fmt.Sprintf("%v %s", err, errMsg)
		log.Printf("[Tunnel %s] Error: %s", t.ID, strings.TrimSpace(combinedErr))

		if t.Type == TypeAWSSSM && t.IsSSO && IsAWSSSOError(combinedErr) {
			_, _ = InvalidateAndRestartSSO(t, combinedErr)
			return
		}
		if errMsg != "" {
			setStatus(t.ID, fmt.Sprintf("error: %s", errMsg))
		} else {
			setStatus(t.ID, fmt.Sprintf("error: %v", err))
		}
	} else {
		// exited on its own
		log.Printf("[Tunnel %s] Exited on its own", t.ID)
		setStatus(t.ID, "stopped")
	}
}

// prepareSSHPrivateKey reads the ssh key from /data/ssh_keys, and copies it to a temp file with 0600 permissions
func prepareSSHKey(keyFilename string) (string, error) {
	if keyFilename == "" {
		return "", nil
	}

	origPath := filepath.Join("/data", "ssh_keys", keyFilename)
	data, err := os.ReadFile(origPath)
	if err != nil {
		return "", fmt.Errorf("failed to read ssh key %s: %v", keyFilename, err)
	}

	b := make([]byte, 16)
	rand.Read(b)
	tmpFile := filepath.Join(os.TempDir(), "gopenvpn_ssh_"+hex.EncodeToString(b))

	if err := os.WriteFile(tmpFile, data, 0600); err != nil {
		return "", fmt.Errorf("failed to write secure ssh key temp file: %v", err)
	}

	return tmpFile, nil
}

// resolveAWSTarget uses the AWS CLI to find a running EC2 instance matching the provided tags.
func resolveAWSTarget(ctx context.Context, tags map[string]string, profile string) (string, error) {
	if len(tags) == 0 {
		return "", fmt.Errorf("no target tags provided to find the SSM target")
	}

	args := []string{"ec2", "describe-instances"}
	if profile != "default" && profile != "" {
		args = append(args, "--profile", profile)
	}

	args = append(args, "--filters")
	for k, v := range tags {
		args = append(args, fmt.Sprintf("Name=tag:%s,Values=%s", k, v))
	}
	args = append(args, "Name=instance-state-name,Values=running")
	args = append(args, "--query", "Reservations[0].Instances[0].InstanceId", "--output", "text")

	cmd := exec.CommandContext(ctx, "aws", args...)

	out, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("failed to query EC2 instances: %s - %v", strings.TrimSpace(string(out)), err)
	}

	instanceID := strings.TrimSpace(string(out))
	if instanceID == "None" || instanceID == "null" || instanceID == "" {
		return "", fmt.Errorf("no running EC2 instances found matching the provided tags")
	}

	return instanceID, nil
}

// getFreePort requests a random open port from the OS on the loopback interface.
func getFreePort() (int, error) {
	addr, err := net.ResolveTCPAddr("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	l, err := net.ListenTCP("tcp", addr)
	if err != nil {
		return 0, err
	}
	port := l.Addr().(*net.TCPAddr).Port
	l.Close()
	return port, nil
}

// serveTCPForward forwards accepted connections from an already-bound listener to dialAddr.
func serveTCPForward(ctx context.Context, listener net.Listener, dialAddr string) {
	defer listener.Close()

	go func() {
		<-ctx.Done()
		listener.Close()
	}()

	for {
		conn, err := listener.Accept()
		if err != nil {
			return // triggered when listener is closed by context
		}

		go func(src net.Conn) {
			defer src.Close()
			dst, err := net.Dial("tcp", dialAddr)
			if err != nil {
				log.Printf("[TCP Forward] Error dialing %s: %v", dialAddr, err)
				return
			}
			defer dst.Close()

			// Bi-directional copy with sync
			errc := make(chan error, 2)
			go func() {
				_, err := io.Copy(dst, src)
				errc <- err
			}()
			go func() {
				_, err := io.Copy(src, dst)
				errc <- err
			}()
			
			<-errc // Wait for first io.Copy to finish (either EOF or error)
		}(conn)
	}
}

// StopAllTunnels stops all running tunnels
func StopAllTunnels() {
	managerMu.Lock()
	defer managerMu.Unlock()
	for id, active := range activeTunnels {
		if active.Cancel != nil {
			active.Cancel()
		}
		delete(activeTunnels, id)
	}
}
