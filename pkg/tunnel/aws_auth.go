package tunnel

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/json"
	"errors"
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

// ErrSSORequired indicates the tunnel requires AWS SSO login before starting.
var ErrSSORequired = errors.New("AWS SSO authentication required")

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
	ssoSessions    = make(map[string]*SSOAuthSession)
	ssoInvalidated = make(map[string]bool)
	lastSSOLoginAt = make(map[string]time.Time)
	ssoSessionsMu  sync.RWMutex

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

// ssoCacheFileForStartURL computes the exact AWS CLI SSO cache filename: sha1(startUrl).json
func ssoCacheFileForStartURL(ssoStartURL string) (string, error) {
	awsDir, err := GetAWSDir()
	if err != nil {
		return "", err
	}
	sum := sha1.Sum([]byte(strings.TrimSpace(ssoStartURL)))
	filename := fmt.Sprintf("%x.json", sum)
	return filepath.Join(awsDir, "sso", "cache", filename), nil
}

// hasValidCachedSSOTokenForURL checks the exact SHA-1 cache file AWS CLI uses for the tunnel's sso_start_url.
func hasValidCachedSSOTokenForURL(ssoStartURL string) bool {
	cleanURL := strings.TrimSpace(ssoStartURL)
	if cleanURL == "" {
		return false
	}
	cacheFile, err := ssoCacheFileForStartURL(cleanURL)
	if err != nil {
		return false
	}
	data, err := os.ReadFile(cacheFile)
	if err != nil {
		return false
	}
	var tok ssoCacheToken
	if err := json.Unmarshal(data, &tok); err != nil {
		return false
	}
	if tok.AccessToken == "" || tok.ExpiresAt == "" {
		return false
	}
	if tok.StartURL != "" && strings.TrimSpace(tok.StartURL) != cleanURL {
		return false
	}
	expStr := strings.ReplaceAll(tok.ExpiresAt, "UTC", "Z")
	if exp, err := time.Parse(time.RFC3339, expStr); err == nil {
		return exp.After(time.Now().UTC().Add(30 * time.Second))
	}
	return false
}

// CheckSSOAuthenticatedForTunnel verifies SSO status specifically for the given tunnel's sso_start_url
// and respects runtime invalidations triggered by AWS CLI token errors.
func CheckSSOAuthenticatedForTunnel(t Tunnel) bool {
	if t.Type != TypeAWSSSM || !t.IsSSO {
		return true
	}

	ssoSessionsMu.RLock()
	invalidated := ssoInvalidated[t.ID]
	ssoSessionsMu.RUnlock()
	if invalidated {
		return false
	}

	if strings.TrimSpace(t.SSOStartURL) != "" {
		return hasValidCachedSSOTokenForURL(t.SSOStartURL)
	}

	return CheckSSOAuthenticated(t.AWSProfile)
}

// CheckSSOAuthenticated checks if an AWS profile has valid credentials via STS.
func CheckSSOAuthenticated(profile string) bool {
	if profile == "" {
		profile = "default"
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	cmd := exec.CommandContext(ctx, "aws", "sts", "get-caller-identity", "--profile", profile)
	return cmd.Run() == nil
}

// IsAWSSSOError detects AWS CLI SSO / credential errors that require resetting SSO state.
func IsAWSSSOError(msg string) bool {
	lower := strings.ToLower(msg)
	patterns := []string{
		"error loading sso token",
		"token for ",
		"does not exist",
		"sso session",
		"expiredtoken",
		"token has expired",
		"security token",
		"unauthorized",
		"unable to locate credentials",
		"invalidgrant",
		"error retrieving sso",
		"exit status 255",
		"exit status 254",
	}
	for _, p := range patterns {
		if strings.Contains(lower, p) {
			return true
		}
	}
	return false
}

// InvalidateAndRestartSSO resets the tunnel's SSO authentication status, removes stale cached token,
// and triggers a fresh SSO login flow automatically.
func InvalidateAndRestartSSO(t Tunnel, reason string) (*SSOAuthSession, error) {
	log.Printf("[Tunnel %s] SSO token error detected (%s). Resetting SSO status...", t.ID, reason)

	if strings.TrimSpace(t.SSOStartURL) != "" {
		if cacheFile, err := ssoCacheFileForStartURL(t.SSOStartURL); err == nil {
			_ = os.Remove(cacheFile)
		}
	}

	ssoSessionsMu.Lock()
	ssoInvalidated[t.ID] = true
	lastLogin := lastSSOLoginAt[t.ID]
	ssoSessionsMu.Unlock()

	setStatus(t.ID, "needs_login")

	// Avoid an infinite re-login loop if a fresh login just succeeded within the last 20 seconds
	if !lastLogin.IsZero() && time.Since(lastLogin) < 20*time.Second {
		log.Printf("[Tunnel %s] Skipping automatic SSO re-trigger (recent login <20s ago); manual re-auth enabled.", t.ID)
		return nil, nil
	}

	return StartSSOLogin(t)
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
			ssoInvalidated[t.ID] = true
			setStatus(t.ID, "needs_login")
			ssoSessionsMu.Unlock()
		} else {
			delete(ssoInvalidated, t.ID)
			lastSSOLoginAt[t.ID] = time.Now()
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
