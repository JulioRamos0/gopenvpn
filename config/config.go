package config

import (
	"fmt"
	"os"
	"strconv"
)

// Version is set at build time via -ldflags "-X gopenvpn/config.Version=..."
var Version = "dev"

type Config struct {
	Port           int
	OpenVPNProfile string
	AWSVPNProfile  string
}

func LoadConfig() (*Config, error) {
	portStr := os.Getenv("PORT")
	port := 8080
	if portStr != "" {
		p, err := strconv.Atoi(portStr)
		if err != nil {
			return nil, fmt.Errorf("invalid PORT environment variable: %w", err)
		}
		port = p
	}

	if port < 1024 {
		return nil, fmt.Errorf("invalid PORT %d: cannot use privileged ports (< 1024) for security reasons", port)
	}

	profileB64 := os.Getenv("OPENVPN_PROFILE")
	awsProfileB64 := os.Getenv("AWSVPN_PROFILE")
	if profileB64 == "" && awsProfileB64 == "" {
		return nil, fmt.Errorf("neither OPENVPN_PROFILE nor AWSVPN_PROFILE environment variable is defined")
	}

	return &Config{
		Port:           port,
		OpenVPNProfile: profileB64,
		AWSVPNProfile:  awsProfileB64,
	}, nil
}
