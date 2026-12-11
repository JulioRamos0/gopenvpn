package tunnel

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

// SSOAuthSession tracks active AWS SSO login process
type SSOAuthSession struct {
	AuthURL   string             `json:"auth_url"`
	UserCode  string             `json:"user_code"`
	ExpiresAt time.Time          `json:"expires_at"`
	Done      bool               `json:"done"`
	Error     string             `json:"error,omitempty"`
	cancel    context.CancelFunc `json:"-"`
}

var (
	ssoSessions   = make(map[string]*SSOAuthSession)
	ssoSessionsMu sync.RWMutex

	reSSOURL  = regexp.MustCompile(`https://[^\s]+`)
	reSSOCode = regexp.MustCompile(`\b([A-Z0-9]{4}-[A-Z0-9]{4})\b`)
)

// GetAWSDir returns the path to ~/.aws directory in a cross-platform way.
func GetAWSDir() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	awsDir := filepath.Join(home, ".aws")
	if err := os.MkdirAll(awsDir, 0700); err != nil {
		return "", err
	}
	return awsDir, nil
}

// EnsureAWSConfig writes or updates the ~/.aws/config and ~/.aws/credentials files
// for the given tunnel if it defines specific AWS parameters.
func EnsureAWSConfig(t Tunnel) error {
	if t.Type != TypeAWSSSM {
		return nil
	}

	profile := strings.TrimSpace(t.AWSProfile)
	if profile == "" {
		profile = "default"
	}

	awsDir, err := GetAWSDir()
	if err != nil {
		return fmt.Errorf("unable to access AWS directory: %v", err)
	}

	configFile := filepath.Join(awsDir, "config")
	credsFile := filepath.Join(awsDir, "credentials")

	if t.IsSSO {
		// Update ~/.aws/config with SSO profile
		return updateAWSConfigFileSSO(configFile, profile, t)
	}

	// Static credentials
	if t.AWSAccessKeyID != "" && t.AWSSecretAccessKey != "" {
		if err := updateAWSCredentialsFileStatic(credsFile, profile, t); err != nil {
			return err
		}
		if t.Region != "" {
			if err := updateAWSConfigFileRegion(configFile, profile, t.Region); err != nil {
				return err
			}
		}
	}

	return nil
}

func updateAWSConfigFileSSO(configFile, profile string, t Tunnel) error {
	sectionHeader := fmt.Sprintf("[profile %s]", profile)
	if profile == "default" {
		sectionHeader = "[default]"
	}

	region := t.Region
	if region == "" {
		region = t.SSORegion
	}

	lines := []string{
		sectionHeader,
		fmt.Sprintf("sso_start_url = %s", t.SSOStartURL),
		fmt.Sprintf("sso_region = %s", t.SSORegion),
		fmt.Sprintf("sso_account_id = %s", t.SSOAccountID),
		fmt.Sprintf("sso_role_name = %s", t.SSORoleName),
	}
	if region != "" {
		lines = append(lines, fmt.Sprintf("region = %s", region))
	}
	lines = append(lines, "output = json")

	return upsertINISection(configFile, sectionHeader, lines)
}

func updateAWSCredentialsFileStatic(credsFile, profile string, t Tunnel) error {
	sectionHeader := fmt.Sprintf("[%s]", profile)
	lines := []string{
		sectionHeader,
		fmt.Sprintf("aws_access_key_id = %s", t.AWSAccessKeyID),
		fmt.Sprintf("aws_secret_access_key = %s", t.AWSSecretAccessKey),
	}
	if t.AWSSessionToken != "" {
		lines = append(lines, fmt.Sprintf("aws_session_token = %s", t.AWSSessionToken))
	}
	return upsertINISection(credsFile, sectionHeader, lines)
}

func updateAWSConfigFileRegion(configFile, profile, region string) error {
	sectionHeader := fmt.Sprintf("[profile %s]", profile)
	if profile == "default" {
		sectionHeader = "[default]"
	}
	lines := []string{
		sectionHeader,
		fmt.Sprintf("region = %s", region),
		"output = json",
	}
	return upsertINISection(configFile, sectionHeader, lines)
}

// upsertINISection updates or appends a section in an INI file
func upsertINISection(filename, sectionHeader string, newSectionLines []string) error {
	var existingContent []byte
	if data, err := os.ReadFile(filename); err == nil {
		existingContent = data
	}

	scanner := bufio.NewScanner(bytes.NewReader(existingContent))
	var outLines []string
	inTargetSection := false
	replaced := false

	for scanner.Scan() {
		line := scanner.Text()
		trimmed := strings.TrimSpace(line)

		if strings.HasPrefix(trimmed, "[") && strings.HasSuffix(trimmed, "]") {
			if strings.EqualFold(trimmed, sectionHeader) {
				inTargetSection = true
				replaced = true
				outLines = append(outLines, newSectionLines...)
				continue
			} else if inTargetSection {
				inTargetSection = false
			}
		}

		if !inTargetSection {
			outLines = append(outLines, line)
		}
	}

	if err := scanner.Err(); err != nil {
		return fmt.Errorf("error reading config file: %v", err)
	}

	if !replaced {
		if len(outLines) > 0 && strings.TrimSpace(outLines[len(outLines)-1]) != "" {
			outLines = append(outLines, "")
		}
		outLines = append(outLines, newSectionLines...)
	}

	content := strings.Join(outLines, "\n") + "\n"
	return os.WriteFile(filename, []byte(content), 0600)
}

type ssoCacheToken struct {
	StartURL    string `json:"startUrl"`
	AccessToken string `json:"accessToken"`
	ExpiresAt   string `json:"expiresAt"`
}

// hasValidCachedSSOToken performs an instant (<1ms) check on ~/.aws/sso/cache/*.json
// so periodic UI polling never blocks on slow DNS/network calls.
func hasValidCachedSSOToken() bool {
	awsDir, err := GetAWSDir()
	if err != nil {
		return false
	}
	cacheDir := filepath.Join(awsDir, "sso", "cache")
	entries, err := os.ReadDir(cacheDir)
	if err != nil {
		return false
	}
	now := time.Now().UTC()
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(cacheDir, entry.Name()))
		if err != nil {
			continue
		}
		var tok ssoCacheToken
		if err := json.Unmarshal(data, &tok); err != nil {
			continue
		}
		if tok.AccessToken == "" || tok.ExpiresAt == "" {
			continue
		}
		// AWS CLI writes RFC3339 / ISO8601 UTC timestamps (e.g. "2026-12-11T08:39:35Z" or "...UTC")
		expStr := strings.ReplaceAll(tok.ExpiresAt, "UTC", "Z")
		if exp, err := time.Parse(time.RFC3339, expStr); err == nil {
			if exp.After(now.Add(30 * time.Second)) {
				return true
			}
		}
	}
	return false
}

// CheckSSOAuthenticated checks if the AWS SSO profile has a valid cached token,
// falling back to `aws sts get-caller-identity` only when needed.
func CheckSSOAuthenticated(profile string) bool {
	if hasValidCachedSSOToken() {
		return true
	}

	if profile == "" {
		profile = "default"
	}

	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()

	cmd := exec.CommandContext(ctx, "aws", "sts", "get-caller-identity", "--profile", profile)
	return cmd.Run() == nil
}

// GetSSOSession returns the current SSO auth session for a tunnel
func GetSSOSession(tunnelID string) (*SSOAuthSession, bool) {
	ssoSessionsMu.RLock()
	defer ssoSessionsMu.RUnlock()
	sess, exists := ssoSessions[tunnelID]
	if !exists {
		return nil, false
	}
	return sess, true
}

// StartSSOLogin triggers `aws sso login --profile <profile> --no-browser` and captures the verification link
func StartSSOLogin(t Tunnel) (*SSOAuthSession, error) {
	if t.Type != TypeAWSSSM || !t.IsSSO {
		return nil, fmt.Errorf("tunnel %s is not configured for AWS SSO", t.ID)
	}

	profile := strings.TrimSpace(t.AWSProfile)
	if profile == "" {
		profile = "default"
	}

	// Ensure config is written
	if err := EnsureAWSConfig(t); err != nil {
		return nil, fmt.Errorf("failed to prepare AWS config: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)

	ssoSessionsMu.Lock()
	if prev, exists := ssoSessions[t.ID]; exists && !prev.Done && prev.cancel != nil {
		prev.cancel()
	}
	sess := &SSOAuthSession{
		ExpiresAt: time.Now().Add(10 * time.Minute),
		cancel:    cancel,
	}
	ssoSessions[t.ID] = sess
	ssoSessionsMu.Unlock()

	setStatus(t.ID, "authenticating")

	cmd := exec.CommandContext(ctx, "aws", "sso", "login", "--profile", profile, "--no-browser")
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		cancel()
		ssoSessionsMu.Lock()
		sess.Error = err.Error()
		sess.Done = true
		ssoSessionsMu.Unlock()
		setStatus(t.ID, "error: "+err.Error())
		return nil, err
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		cancel()
		stdout.Close()
		return nil, err
	}

	if err := cmd.Start(); err != nil {
		cancel()
		ssoSessionsMu.Lock()
		sess.Error = err.Error()
		sess.Done = true
		ssoSessionsMu.Unlock()
		setStatus(t.ID, "error: "+err.Error())
		return nil, err
	}

	r := io.MultiReader(stdout, stderr)
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 64*1024), 256*1024)

	// Stream reader in background to capture auth URL & code
	go func() {
		defer cancel()
		expectAutofillURL := false

		for scanner.Scan() {
			line := scanner.Text()
			log.Printf("[AWS SSO %s] %s", profile, line)

			if strings.Contains(strings.ToLower(line), "autofill") {
				expectAutofillURL = true
			}

			// Capture verification URL (supports signin.aws, awsapps.com, and amazonaws.com)
			if match := reSSOURL.FindString(line); match != "" {
				cleanURL := strings.TrimSpace(match)
				ssoSessionsMu.Lock()
				if sess.AuthURL == "" || expectAutofillURL || strings.Contains(cleanURL, "user_code=") {
					sess.AuthURL = cleanURL
					expectAutofillURL = false
				}
				if strings.Contains(sess.AuthURL, "user_code=") {
					parts := strings.Split(sess.AuthURL, "user_code=")
					if len(parts) > 1 {
						codePart := strings.Split(parts[1], "&")[0]
						if codeMatch := reSSOCode.FindString(codePart); codeMatch != "" {
							sess.UserCode = codeMatch
						}
					}
				}
				ssoSessionsMu.Unlock()
			}

			// Capture User Code (XXXX-XXXX) from text output
			if !strings.Contains(line, "http") {
				if codeMatch := reSSOCode.FindString(line); codeMatch != "" {
					ssoSessionsMu.Lock()
					if sess.UserCode == "" {
						sess.UserCode = codeMatch
					}
					ssoSessionsMu.Unlock()
				}
			}
		}

		if err := scanner.Err(); err != nil {
			log.Printf("[AWS SSO %s] Error reading process output: %v", profile, err)
		}

		// Wait for command completion
		waitErr := cmd.Wait()
		ssoSessionsMu.Lock()
		sess.Done = true
		if waitErr != nil {
			sess.Error = waitErr.Error()
			setStatus(t.ID, "needs_login")
			ssoSessionsMu.Unlock()
		} else {
			log.Printf("[AWS SSO %s] Authentication successful! Auto-starting tunnel %s...", profile, t.Name)
			setStatus(t.ID, "stopped")
			ssoSessionsMu.Unlock()

			// Automatically start the tunnel once SSO authorization completes
			if err := StartTunnel(t); err != nil {
				log.Printf("[AWS SSO %s] Auto-start tunnel error: %v", profile, err)
			}
		}
	}()

	// Wait up to 8 seconds to catch the URL and code immediately for initial API response
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		ssoSessionsMu.RLock()
		hasURL := sess.AuthURL != ""
		hasCode := sess.UserCode != ""
		isDone := sess.Done
		ssoSessionsMu.RUnlock()
		if (hasURL && hasCode) || isDone {
			break
		}
		time.Sleep(150 * time.Millisecond)
	}

	return sess, nil
}
