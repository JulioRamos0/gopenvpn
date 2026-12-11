package api

import (
	"encoding/json"
	"net/http"

	"gopenvpn/config"
	"gopenvpn/pkg/proxy"
	"gopenvpn/pkg/tunnel"
	"gopenvpn/pkg/vpn"
)

type startRequest struct {
	Profile string `json:"profile"`
}

func StartHandler(cfg *config.Config) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}

		var req startRequest
		_ = json.NewDecoder(r.Body).Decode(&req)

		profileType := req.Profile
		if profileType == "" {
			if cfg.OpenVPNProfile != "" {
				profileType = vpn.ProfileOpenVPN
			} else {
				profileType = vpn.ProfileAWSVPN
			}
		}

		var profileB64 string
		switch profileType {
		case vpn.ProfileAWSVPN:
			profileB64 = cfg.AWSVPNProfile
		case vpn.ProfileOpenVPN:
			profileB64 = cfg.OpenVPNProfile
		default:
			json.NewEncoder(w).Encode(map[string]interface{}{"error": "invalid VPN profile"})
			return
		}

		if profileB64 == "" {
			json.NewEncoder(w).Encode(map[string]interface{}{"error": "selected VPN profile is not configured"})
			return
		}

		if err := vpn.InitVPN(profileB64, profileType); err != nil {
			json.NewEncoder(w).Encode(map[string]interface{}{"error": err.Error()})
			return
		}

		status, url, logs, err := vpn.StartSession(profileType, func() {
			proxy.StartAllProxies()
		})
		if err != nil {
			json.NewEncoder(w).Encode(map[string]interface{}{"error": err.Error(), "logs": logs})
			return
		}

		if status == "auth_required" {
			json.NewEncoder(w).Encode(map[string]interface{}{"url": url, "status": "auth_required"})
			return
		}

		proxy.StartAllProxies()

		json.NewEncoder(w).Encode(map[string]interface{}{"status": "connected", "profile": profileType})
	}
}

func StopHandler() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}

		vpn.StopSession()
		proxy.StopAllProxies()
		tunnel.StopAllTunnels()

		json.NewEncoder(w).Encode(map[string]interface{}{"status": "disconnected"})
	}
}

func StatusHandler(cfg *config.Config) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}

		var available []string
		if cfg.OpenVPNProfile != "" {
			available = append(available, vpn.ProfileOpenVPN)
		}
		if cfg.AWSVPNProfile != "" {
			available = append(available, vpn.ProfileAWSVPN)
		}

		connected := vpn.IsTunActive()
		activeProfile := ""
		if connected {
			activeProfile = vpn.GetActiveProfile()
		}

		json.NewEncoder(w).Encode(map[string]interface{}{
			"connected":          connected,
			"active_profile":     activeProfile,
			"available_profiles": available,
			"version":            config.Version,
		})
	}
}
