// Package config loads the host list and service settings.
//
// Host facts (addresses, certificate names) come from a YAML file supplied at
// deploy time. Secrets never live in that file: each one is named by an
// environment variable that the file points at.
package config

import (
	"crypto/x509"
	"errors"
	"fmt"
	"os"
	"regexp"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// Config is the whole service configuration.
type Config struct {
	Listen  string `yaml:"listen"`
	DataDir string `yaml:"data_dir"`
	// AMTCAFile is the PEM bundle that signed the AMT TLS certificates.
	AMTCAFile string `yaml:"amt_ca_file"`
	// IdleTimeout keeps an upstream console session open this long after the
	// last viewer or agent call, so a burst of agent calls reuses it.
	IdleTimeout Duration `yaml:"idle_timeout"`
	// PowerPoll is how often AMT power state is refreshed in the background.
	PowerPoll Duration `yaml:"power_poll"`
	// AgentLease releases an agent's control of a host after this much input silence.
	AgentLease Duration `yaml:"agent_lease"`
	Hosts      []Host   `yaml:"hosts"`
	GLKVM      *GLKVM   `yaml:"glkvm"`

	// Secrets, read from the environment by Load.
	AdminPassword string         `yaml:"-"`
	AgentToken    string         `yaml:"-"`
	CAPool        *x509.CertPool `yaml:"-"`
}

// Host is one machine the console can reach.
type Host struct {
	Name        string `yaml:"name"`
	Description string `yaml:"description"`
	AMT         *AMT   `yaml:"amt"`
}

// AMT holds the Intel AMT connection facts for one host.
type AMT struct {
	Address string `yaml:"address"`
	// ServerName is the DNS name the host's AMT certificate must carry.
	ServerName string `yaml:"server_name"`
	// LegacyTLS adds RSA key-exchange cipher suites (needed by ME 11).
	LegacyTLS   bool   `yaml:"legacy_tls"`
	Username    string `yaml:"username"`
	PasswordEnv string `yaml:"password_env"`

	Password string `yaml:"-"`
}

// GLKVM describes one PiKVM-compatible IP-KVM (GL.iNet Comet) that can be
// cabled to any host.
type GLKVM struct {
	URL         string `yaml:"url"`
	Username    string `yaml:"username"`
	PasswordEnv string `yaml:"password_env"`
	// PinSHA256 is the hex SHA-256 of the device's TLS leaf certificate.
	PinSHA256 string  `yaml:"pin_sha256"`
	FPS       float64 `yaml:"fps"`

	Password string `yaml:"-"`
}

// Duration is a time.Duration that reads "90s" style strings from YAML.
type Duration time.Duration

func (d *Duration) UnmarshalYAML(n *yaml.Node) error {
	v, err := time.ParseDuration(n.Value)
	if err != nil {
		return err
	}
	*d = Duration(v)
	return nil
}

var nameRE = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,31}$`)

// Load reads the YAML file at path and the secrets it names from the environment.
func Load(path string) (*Config, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return parse(raw, os.Getenv)
}

func parse(raw []byte, getenv func(string) string) (*Config, error) {
	c := &Config{}
	dec := yaml.NewDecoder(strings.NewReader(string(raw)))
	dec.KnownFields(true)
	if err := dec.Decode(c); err != nil {
		return nil, fmt.Errorf("config: %w", err)
	}
	if c.Listen == "" {
		c.Listen = ":8080"
	}
	if c.DataDir == "" {
		c.DataDir = "/data"
	}
	if c.IdleTimeout == 0 {
		c.IdleTimeout = Duration(90 * time.Second)
	}
	if c.PowerPoll == 0 {
		c.PowerPoll = Duration(60 * time.Second)
	}
	if c.AgentLease == 0 {
		c.AgentLease = Duration(120 * time.Second)
	}
	c.AdminPassword = getenv("ADMIN_PASSWORD")
	c.AgentToken = getenv("AGENT_TOKEN")
	var errs []error
	if len(c.AdminPassword) < 12 {
		errs = append(errs, errors.New("ADMIN_PASSWORD must be set (12+ characters)"))
	}
	if len(c.AgentToken) < 24 {
		errs = append(errs, errors.New("AGENT_TOKEN must be set (24+ characters)"))
	}
	seen := map[string]bool{}
	anyAMT := false
	for i := range c.Hosts {
		h := &c.Hosts[i]
		if !nameRE.MatchString(h.Name) {
			errs = append(errs, fmt.Errorf("host %q: name must match %s", h.Name, nameRE))
		}
		if seen[h.Name] {
			errs = append(errs, fmt.Errorf("host %q: duplicate", h.Name))
		}
		seen[h.Name] = true
		if a := h.AMT; a != nil {
			anyAMT = true
			if a.Address == "" || a.ServerName == "" || a.PasswordEnv == "" {
				errs = append(errs, fmt.Errorf("host %q: amt needs address, server_name, password_env", h.Name))
			}
			if a.Username == "" {
				a.Username = "admin"
			}
			a.Password = getenv(a.PasswordEnv)
			if a.Password == "" {
				errs = append(errs, fmt.Errorf("host %q: env %s is empty", h.Name, a.PasswordEnv))
			}
		}
	}
	if anyAMT {
		pem, err := os.ReadFile(c.AMTCAFile)
		if err != nil {
			errs = append(errs, fmt.Errorf("amt_ca_file: %w", err))
		} else {
			c.CAPool = x509.NewCertPool()
			if !c.CAPool.AppendCertsFromPEM(pem) {
				errs = append(errs, errors.New("amt_ca_file: no certificates found"))
			}
		}
	}
	if g := c.GLKVM; g != nil {
		if g.URL == "" || g.PasswordEnv == "" {
			errs = append(errs, errors.New("glkvm needs url and password_env"))
		}
		g.URL = strings.TrimRight(g.URL, "/")
		if g.Username == "" {
			g.Username = "admin"
		}
		g.PinSHA256 = strings.ToLower(strings.ReplaceAll(g.PinSHA256, ":", ""))
		if len(g.PinSHA256) != 64 {
			errs = append(errs, errors.New("glkvm.pin_sha256 must be the 64-hex SHA-256 of the device certificate"))
		}
		if g.FPS <= 0 {
			g.FPS = 4
		}
		g.Password = getenv(g.PasswordEnv)
		if g.Password == "" {
			errs = append(errs, fmt.Errorf("glkvm: env %s is empty", g.PasswordEnv))
		}
	}
	if len(c.Hosts) == 0 {
		errs = append(errs, errors.New("no hosts configured"))
	}
	if len(errs) > 0 {
		return nil, errors.Join(errs...)
	}
	return c, nil
}

// Host returns the named host or nil.
func (c *Config) Host(name string) *Host {
	for i := range c.Hosts {
		if c.Hosts[i].Name == name {
			return &c.Hosts[i]
		}
	}
	return nil
}
