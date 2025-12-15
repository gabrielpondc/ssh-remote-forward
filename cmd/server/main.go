package main

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
)

//go:embed static/*
var embeddedStatic embed.FS

type ForwardConfig struct {
	Name       string `json:"name,omitempty"`
	LocalPort  int    `json:"local_port"`
	RemoteHost string `json:"remote_host"`
	RemotePort int    `json:"remote_port"`
	BindAddr   string `json:"bind_addr,omitempty"`
	Enabled    bool   `json:"enabled,omitempty"`
}

type ServerConfig struct {
	Name           string `json:"name"`
	Host           string `json:"host"`
	Port           int    `json:"port"`
	User           string `json:"user"`
	Password       string `json:"password,omitempty"`
	PrivateKeyPath string `json:"private_key_path,omitempty"`
	Passphrase     string `json:"passphrase,omitempty"`
	KnownHostsPath string `json:"known_hosts_path,omitempty"`
	// Bastion host configuration
	BastionHost       string          `json:"bastion_host,omitempty"`
	BastionPort       int             `json:"bastion_port,omitempty"`
	BastionUser       string          `json:"bastion_user,omitempty"`
	BastionPassword   string          `json:"bastion_password,omitempty"`
	BastionPrivateKey string          `json:"bastion_private_key,omitempty"`
	BastionRequireOTP bool            `json:"bastion_require_otp,omitempty"`
	RequireOTP        bool            `json:"require_otp,omitempty"`
	Forwards          []ForwardConfig `json:"forwards"`
}

type Config struct {
	ListenAddr string         `json:"listen_addr"`
	Servers    []ServerConfig `json:"servers"`
}

type Tunnel struct {
	serverName string
	forward    ForwardConfig

	mu       sync.Mutex
	client   *ssh.Client
	listener net.Listener
	ctx      context.Context
	cancel   context.CancelFunc
	running  bool
}

type Manager struct {
	cfg     *Config
	mu      sync.Mutex
	tunnels map[string]*Tunnel // key: serverName:localPort
}

func NewManager(cfg *Config) *Manager {
	return &Manager{cfg: cfg, tunnels: make(map[string]*Tunnel)}
}

func (m *Manager) UpdateConfig(newCfg *Config) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	// In a real hot-reload scenario, we might want to stop removed tunnels or start new ones.
	// For now, we just update the config reference so new Start/Stop calls use the new config.
	// The user might need to restart tunnels manually or we can implement a diff later.
	m.cfg = newCfg
	return nil
}

func (m *Manager) key(server string, localPort int) string {
	return fmt.Sprintf("%s:%d", server, localPort)
}

func (m *Manager) findForward(server string, localPort int) (*ServerConfig, *ForwardConfig, error) {
	for i := range m.cfg.Servers {
		s := &m.cfg.Servers[i]
		if s.Name == server {
			for j := range s.Forwards {
				f := &s.Forwards[j]
				if f.LocalPort == localPort {
					return s, f, nil
				}
			}
			return s, nil, fmt.Errorf("forward not found for local_port %d", localPort)
		}
	}
	return nil, nil, fmt.Errorf("server %q not found", server)
}

func (m *Manager) Start(server string, localPort int, otp, bastionOtp string) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	key := m.key(server, localPort)
	if t, ok := m.tunnels[key]; ok {
		t.mu.Lock()
		running := t.running
		t.mu.Unlock()
		if running {
			return nil // already running
		}
	}

	s, f, err := m.findForward(server, localPort)
	if err != nil {
		return err
	}

	t := &Tunnel{serverName: s.Name, forward: *f}
	t.ctx, t.cancel = context.WithCancel(context.Background())

	// Start in its own goroutine but synchronize on basic errors
	startErr := make(chan error, 1)
	go func() {
		startErr <- t.run(s, otp, bastionOtp)
	}()

	// Wait for initial result (either started or failed)
	select {
	case err := <-startErr:
		if err != nil {
			t.cancel()
			return err
		}
	case <-time.After(2 * time.Second):
		// assume started; errors will surface later via logs
	}

	m.tunnels[key] = t
	return nil
}

func (m *Manager) Stop(server string, localPort int) error {
	m.mu.Lock()
	t, ok := m.tunnels[m.key(server, localPort)]
	m.mu.Unlock()
	if !ok {
		return nil
	}
	t.mu.Lock()
	if t.cancel != nil {
		t.cancel()
	}
	if t.listener != nil {
		_ = t.listener.Close()
	}
	if t.client != nil {
		_ = t.client.Close()
	}
	t.running = false
	t.mu.Unlock()
	return nil
}

func (m *Manager) Status() []map[string]any {
	m.mu.Lock()
	defer m.mu.Unlock()
	var result []map[string]any
	for _, s := range m.cfg.Servers {
		item := map[string]any{
			"name":     s.Name,
			"host":     s.Host,
			"port":     s.Port,
			"user":     s.User,
			"forwards": []map[string]any{},
		}
		for _, f := range s.Forwards {
			key := m.key(s.Name, f.LocalPort)
			active := false
			if t, ok := m.tunnels[key]; ok {
				t.mu.Lock()
				active = t.running
				t.mu.Unlock()
			}
			item["forwards"] = append(item["forwards"].([]map[string]any), map[string]any{
				"id":          key,
				"local_port":  f.LocalPort,
				"remote_host": f.RemoteHost,
				"remote_port": f.RemotePort,
				"active":      active,
			})
		}
		result = append(result, item)
	}
	return result
}

func (t *Tunnel) run(s *ServerConfig, otp, bastionOtp string) error {
	var client *ssh.Client
	var err error

	// Check if we need to use bastion host
	if s.BastionHost != "" {
		client, err = dialThroughBastion(s, bastionOtp, otp)
		if err != nil {
			return fmt.Errorf("bastion connection failed: %w", err)
		}
	} else {
		cfg, err := buildSSHClientConfig(s, otp, "", "", s.RequireOTP)
		if err != nil {
			return err
		}
		addr := net.JoinHostPort(s.Host, fmt.Sprintf("%d", s.Port))
		client, err = ssh.Dial("tcp", addr, cfg)
		if err != nil {
			return fmt.Errorf("ssh dial failed: %w", err)
		}
	}

	bindAddr := t.forward.BindAddr
	if bindAddr == "" {
		bindAddr = "127.0.0.1"
	}
	localAddr := fmt.Sprintf("%s:%d", bindAddr, t.forward.LocalPort)
	l, err := net.Listen("tcp", localAddr)
	if err != nil {
		_ = client.Close()
		return fmt.Errorf("listen on %s failed: %w", localAddr, err)
	}

	t.mu.Lock()
	t.client = client
	t.listener = l
	t.running = true
	t.mu.Unlock()

	log.Printf("[%s] forwarding local %s -> %s:%d via %s:%d", s.Name, localAddr, t.forward.RemoteHost, t.forward.RemotePort, s.Host, s.Port)

	// Accept loop
	for {
		conn, err := l.Accept()
		if err != nil {
			select {
			case <-t.ctx.Done():
				return nil
			default:
			}
			if ne, ok := err.(net.Error); ok && ne.Temporary() {
				time.Sleep(100 * time.Millisecond)
				continue
			}
			return err
		}
		go t.handleConn(conn)
	}
}

func (t *Tunnel) handleConn(localConn net.Conn) {
	remoteAddr := net.JoinHostPort(t.forward.RemoteHost, fmt.Sprintf("%d", t.forward.RemotePort))
	t.mu.Lock()
	client := t.client
	t.mu.Unlock()

	if client == nil {
		_ = localConn.Close()
		return
	}
	remoteConn, err := client.Dial("tcp", remoteAddr)
	if err != nil {
		log.Printf("dial remote %s failed: %v", remoteAddr, err)
		_ = localConn.Close()
		return
	}

	// Bidirectional copy
	go func() {
		defer localConn.Close()
		defer remoteConn.Close()
		_, _ = io.Copy(remoteConn, localConn)
	}()
	go func() {
		defer localConn.Close()
		defer remoteConn.Close()
		_, _ = io.Copy(localConn, remoteConn)
	}()
}

func buildSSHClientConfig(s *ServerConfig, otp string, keyPath string, password string, requireOTP bool) (*ssh.ClientConfig, error) {
	var authMethods []ssh.AuthMethod

	// Use provided keyPath or fall back to server config
	if keyPath == "" {
		keyPath = s.PrivateKeyPath
	}

	if keyPath != "" {
		// Expand ~
		if strings.HasPrefix(keyPath, "~/") {
			if home, err := os.UserHomeDir(); err == nil {
				keyPath = filepath.Join(home, strings.TrimPrefix(keyPath, "~/"))
			}
		}
		keyData, err := os.ReadFile(keyPath)
		if err != nil {
			return nil, fmt.Errorf("read private key: %w", err)
		}
		var signer ssh.Signer
		if s.Passphrase != "" {
			signer, err = ssh.ParsePrivateKeyWithPassphrase(keyData, []byte(s.Passphrase))
			if err != nil {
				return nil, fmt.Errorf("parse private key with passphrase: %w", err)
			}
		} else {
			signer, err = ssh.ParsePrivateKey(keyData)
			if err != nil {
				return nil, fmt.Errorf("parse private key: %w", err)
			}
		}
		authMethods = append(authMethods, ssh.PublicKeys(signer))
	}

	// Use provided password or fall back to server config
	if password == "" {
		password = s.Password
	}

	if password != "" {
		authMethods = append(authMethods, ssh.Password(password))
	}

	// Add keyboard-interactive for OTP/password (handle 2FA flows)
	if requireOTP || otp != "" {
		// Capture current values for closure
		providedOTP := otp
		providedPassword := password
		fallbackPassword := s.Password

		authMethods = append(authMethods, ssh.KeyboardInteractive(func(user, instruction string, questions []string, echos []bool) ([]string, error) {
			// If OTP is required but not provided at all, fail fast to trigger UI prompt
			if requireOTP && providedOTP == "" {
				return nil, errors.New("OTP required but not provided")
			}

			answers := make([]string, len(questions))
			for i, q := range questions {
				lq := strings.ToLower(q)

				switch {
				// Common OTP prompts
				case strings.Contains(lq, "otp"), strings.Contains(lq, "verification"), strings.Contains(lq, "code"), strings.Contains(lq, "token"):
					if providedOTP != "" {
						answers[i] = providedOTP
					} else {
						return nil, errors.New("OTP required but not provided")
					}

				// Password prompts that may appear as part of keyboard-interactive
				case strings.Contains(lq, "password"):
					if providedPassword != "" {
						answers[i] = providedPassword
					} else if fallbackPassword != "" {
						answers[i] = fallbackPassword
					} else {
						// Leave empty; some servers may not require password here
						answers[i] = ""
					}

				default:
					// Best-effort: prefer OTP if supplied, else password if any
					if providedOTP != "" {
						answers[i] = providedOTP
					} else if providedPassword != "" {
						answers[i] = providedPassword
					} else if fallbackPassword != "" {
						answers[i] = fallbackPassword
					} else {
						answers[i] = ""
					}
				}
			}
			return answers, nil
		}))
	}

	if len(authMethods) == 0 {
		return nil, errors.New("no auth method provided (password or private_key_path)")
	}

	var hostKeyCallback ssh.HostKeyCallback
	if s.KnownHostsPath != "" {
		cb, err := knownhosts.New(s.KnownHostsPath)
		if err != nil {
			return nil, fmt.Errorf("known_hosts: %w", err)
		}
		hostKeyCallback = cb
	} else {
		// Accept any host key (less secure but convenient). Recommend setting known_hosts in config.
		hostKeyCallback = func(hostname string, remote net.Addr, key ssh.PublicKey) error {
			// Optionally, print fingerprint
			_ = remote
			_ = key.Type()
			// No verification
			return nil
		}
	}

	cfg := &ssh.ClientConfig{
		User:            s.User,
		Auth:            authMethods,
		HostKeyCallback: hostKeyCallback,
		Timeout:         10 * time.Second,
	}
	// Support for certificates if needed in future (placeholder to not drop imports like x509)
	return cfg, nil
}

// dialThroughBastion establishes SSH connection through a bastion host
func dialThroughBastion(s *ServerConfig, bastionOTP string, targetOTP string) (*ssh.Client, error) {
	// First connect to bastion
	bastionCfg, err := buildSSHClientConfig(s, bastionOTP, s.BastionPrivateKey, s.BastionPassword, s.BastionRequireOTP)
	if err != nil {
		return nil, fmt.Errorf("bastion config: %w", err)
	}
	bastionCfg.User = s.BastionUser

	bastionPort := s.BastionPort
	if bastionPort == 0 {
		bastionPort = 22
	}

	bastionAddr := net.JoinHostPort(s.BastionHost, fmt.Sprintf("%d", bastionPort))
	bastionClient, err := ssh.Dial("tcp", bastionAddr, bastionCfg)
	if err != nil {
		return nil, fmt.Errorf("bastion dial failed: %w", err)
	}

	// Then connect to target through bastion
	targetAddr := net.JoinHostPort(s.Host, fmt.Sprintf("%d", s.Port))
	targetConn, err := bastionClient.Dial("tcp", targetAddr)
	if err != nil {
		bastionClient.Close()
		return nil, fmt.Errorf("target dial through bastion failed: %w", err)
	}

	// Create SSH client config for target
	targetCfg, err := buildSSHClientConfig(s, targetOTP, s.PrivateKeyPath, s.Password, s.RequireOTP)
	if err != nil {
		targetConn.Close()
		bastionClient.Close()
		return nil, fmt.Errorf("target config: %w", err)
	}

	// Establish SSH connection to target
	ncc, chans, reqs, err := ssh.NewClientConn(targetConn, targetAddr, targetCfg)
	if err != nil {
		targetConn.Close()
		bastionClient.Close()
		return nil, fmt.Errorf("target connection failed: %w", err)
	}

	return ssh.NewClient(ncc, chans, reqs), nil
}

// CORS middleware
func corsMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PUT, DELETE, OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Authorization")

		// Handle preflight requests
		if r.Method == "OPTIONS" {
			w.WriteHeader(http.StatusOK)
			return
		}

		next.ServeHTTP(w, r)
	})
}

func loadConfig(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			// Create default config if file doesn't exist
			defaultCfg := &Config{
				ListenAddr: ":8080",
				Servers:    []ServerConfig{},
			}
			// Save the default config to disk
			bytes, _ := json.MarshalIndent(defaultCfg, "", "  ")
			_ = os.WriteFile(path, bytes, 0644)
			log.Printf("Created default config file: %s", path)
			return defaultCfg, nil
		}
		return nil, err
	}
	var cfg Config
	if err := json.Unmarshal(data, &cfg); err != nil {
		return nil, err
	}
	if cfg.ListenAddr == "" {
		cfg.ListenAddr = ":8080"
	}
	for i := range cfg.Servers {
		if cfg.Servers[i].Port == 0 {
			cfg.Servers[i].Port = 22
		}
	}
	return &cfg, nil
}

func main() {
	log.SetFlags(log.LstdFlags | log.Lshortfile)
	cfg, err := loadConfig("config.json")
	if err != nil {
		log.Fatalf("load config: %v", err)
	}
	mgr := NewManager(cfg)

	// Auto-start enabled forwards
	for _, s := range cfg.Servers {
		for _, f := range s.Forwards {
			if f.Enabled {
				if err := mgr.Start(s.Name, f.LocalPort, "", ""); err != nil {
					log.Printf("auto-start %s:%d failed: %v", s.Name, f.LocalPort, err)
				}
			}
		}
	}

	// Static files
	sub, _ := fs.Sub(embeddedStatic, "static")
	fsrv := http.FileServer(http.FS(sub))
	http.Handle("/static/", http.StripPrefix("/static/", fsrv))
	http.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		// serve index.html
		http.ServeFileFS(w, r, sub, "index.html")
	})

	// APIs
	http.HandleFunc("/api/status", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"servers": mgr.Status(),
		})
	})
	type actionReq struct {
		Server     string `json:"server"`
		LocalPort  int    `json:"local_port"`
		OTP        string `json:"otp,omitempty"`
		BastionOTP string `json:"bastion_otp,omitempty"`
	}
	http.HandleFunc("/api/start", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		var req actionReq
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if req.Server == "" || req.LocalPort == 0 {
			http.Error(w, "server and local_port required", http.StatusBadRequest)
			return
		}
		if err := mgr.Start(req.Server, req.LocalPort, req.OTP, req.BastionOTP); err != nil {
			// Check for OTP-related errors
			errMsg := err.Error()
			// Need to find the server config to check if OTP is required
			s, _, _ := mgr.findForward(req.Server, req.LocalPort)
			if s != nil {
				if s.BastionRequireOTP && req.BastionOTP == "" && (strings.Contains(errMsg, "unable to authenticate") || strings.Contains(errMsg, "OTP required")) {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusUnauthorized)
					json.NewEncoder(w).Encode(map[string]string{
						"error":   "BASTION_OTP_REQUIRED",
						"message": "Bastion OTP is required for this connection",
					})
					return
				}
				if s.RequireOTP && req.OTP == "" && (strings.Contains(errMsg, "unable to authenticate") || strings.Contains(errMsg, "OTP required")) {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusUnauthorized)
					json.NewEncoder(w).Encode(map[string]string{
						"error":   "TARGET_OTP_REQUIRED",
						"message": "Target OTP is required for this connection",
					})
					return
				}
			}

			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	http.HandleFunc("/api/stop", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		var req actionReq
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if req.Server == "" || req.LocalPort == 0 {
			http.Error(w, "server and local_port required", http.StatusBadRequest)
			return
		}
		if err := mgr.Stop(req.Server, req.LocalPort); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})

	http.HandleFunc("/api/test", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}

		var req struct {
			ServerConfig
			OTP        string `json:"otp,omitempty"`
			BastionOTP string `json:"bastion_otp,omitempty"`
		}

		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}

		s := req.ServerConfig

		// Validate minimal fields
		if s.Host == "" || s.Port == 0 || s.User == "" {
			http.Error(w, "host, port, and user are required", http.StatusBadRequest)
			return
		}

		var client *ssh.Client

		// Test connection through bastion if configured
		if s.BastionHost != "" {
			client, err = dialThroughBastion(&s, req.BastionOTP, req.OTP)
			if err != nil {
				// Check if this is an OTP-related error
				errMsg := err.Error()

				// If bastion OTP is required and not provided, and the error suggests auth failure
				if s.BastionRequireOTP && req.BastionOTP == "" && (strings.Contains(errMsg, "unable to authenticate") || strings.Contains(errMsg, "OTP required")) {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusUnauthorized)
					json.NewEncoder(w).Encode(map[string]string{
						"error":   "BASTION_OTP_REQUIRED",
						"message": "Bastion OTP is required for this connection",
					})
					return
				}

				// If target OTP is required and not provided, and the error suggests auth failure
				if s.RequireOTP && req.OTP == "" && (strings.Contains(errMsg, "unable to authenticate") || strings.Contains(errMsg, "OTP required")) {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusUnauthorized)
					json.NewEncoder(w).Encode(map[string]string{
						"error":   "TARGET_OTP_REQUIRED",
						"message": "Target OTP is required for this connection",
					})
					return
				}

				http.Error(w, fmt.Sprintf("connection failed: %v", err), http.StatusBadRequest)
				return
			}
		} else {
			// Direct connection
			clientCfg, err := buildSSHClientConfig(&s, req.OTP, "", "", s.RequireOTP)
			if err != nil {
				http.Error(w, fmt.Sprintf("config error: %v", err), http.StatusBadRequest)
				return
			}

			addr := net.JoinHostPort(s.Host, fmt.Sprintf("%d", s.Port))
			client, err = ssh.Dial("tcp", addr, clientCfg)
			if err != nil {
				// Check if OTP is required and this is an auth failure
				errMsg := err.Error()
				if s.RequireOTP && req.OTP == "" && (strings.Contains(errMsg, "unable to authenticate") || strings.Contains(errMsg, "OTP required")) {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusUnauthorized)
					json.NewEncoder(w).Encode(map[string]string{
						"error":   "TARGET_OTP_REQUIRED",
						"message": "Target OTP is required for this connection",
					})
					return
				}
				http.Error(w, fmt.Sprintf("connection failed: %v", err), http.StatusBadRequest)
				return
			}
		}
		defer client.Close()

		w.WriteHeader(http.StatusNoContent)
	})

	http.HandleFunc("/api/config", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			var newCfg Config
			if err := json.NewDecoder(r.Body).Decode(&newCfg); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			// Basic validation
			if newCfg.ListenAddr == "" {
				newCfg.ListenAddr = ":8080"
			}

			// Update memory
			if err := mgr.UpdateConfig(&newCfg); err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}

			// Save to disk
			bytes, err := json.MarshalIndent(newCfg, "", "  ")
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			if err := os.WriteFile("config.json", bytes, 0644); err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			w.WriteHeader(http.StatusNoContent)
			return
		}

		if r.Method == http.MethodGet {
			w.Header().Set("Content-Type", "application/json")
			mgr.mu.Lock()
			defer mgr.mu.Unlock()
			_ = json.NewEncoder(w).Encode(mgr.cfg)
			return
		}

		w.WriteHeader(http.StatusMethodNotAllowed)
	})

	log.Printf("listening on %s", cfg.ListenAddr)
	log.Fatal(http.ListenAndServe(cfg.ListenAddr, corsMiddleware(http.DefaultServeMux)))
}
