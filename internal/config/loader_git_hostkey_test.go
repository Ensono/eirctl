package config

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/rsa"
	"encoding/pem"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Ensono/eirctl/internal/schema"
	gitssh "github.com/go-git/go-git/v5/plumbing/transport/ssh"
	"github.com/kevinburke/ssh_config"
	"github.com/sirupsen/logrus"
	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
)

type redirectSSHConfig struct {
	port string
}

func (c redirectSSHConfig) Get(_ string, key string) string {
	switch key {
	case "Hostname":
		return "127.0.0.1"
	case "Port":
		return c.port
	default:
		return ""
	}
}

func TestCloneRejectsLegacyExceptionAtReResolvedEndpoint(t *testing.T) {
	for _, mode := range []string{"CTR", "RSA"} {
		t.Run(mode, func(t *testing.T) {
			listener, err := net.Listen("tcp4", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer listener.Close()
			_, port, err := net.SplitHostPort(listener.Addr().String())
			if err != nil {
				t.Fatal(err)
			}
			allowedPort := "1"
			if port == allowedPort {
				allowedPort = "2"
			}
			allowedAddress := net.JoinHostPort("127.0.0.1", allowedPort)
			previous := gitssh.DefaultSSHConfig
			gitssh.DefaultSSHConfig = redirectSSHConfig{port: port}
			t.Cleanup(func() { gitssh.DefaultSSHConfig = previous })

			identity, err := ssh.MarshalPrivateKey(newEd25519Key(t), "")
			if err != nil {
				t.Fatal(err)
			}
			identityPath := filepath.Join(t.TempDir(), "identity")
			if err := os.WriteFile(identityPath, pem.EncodeToMemory(identity), 0600); err != nil {
				t.Fatal(err)
			}
			var hostKey any = newEd25519Key(t)
			if mode == "RSA" {
				hostKey, err = rsa.GenerateKey(rand.Reader, 1024)
				if err != nil {
					t.Fatal(err)
				}
			}
			host, err := ssh.NewSignerFromKey(hostKey)
			if err != nil {
				t.Fatal(err)
			}
			knownHosts := writeKnownHosts(t, knownhosts.Normalize(listener.Addr().String()), host.PublicKey())
			configPath := filepath.Join(t.TempDir(), "config")
			text := fmt.Sprintf("Host 127.0.0.1\n  IdentityFile %q\n  UserKnownHostsFile %q\n", identityPath, knownHosts)
			if err := os.WriteFile(configPath, []byte(text), 0600); err != nil {
				t.Fatal(err)
			}
			t.Setenv(GitSshCommandVar, fmt.Sprintf("ssh -F %q", configPath))
			t.Setenv(GitSshPassphrase, "")
			if err := os.Unsetenv(GitSshPassphrase); err != nil {
				t.Fatal(err)
			}
			t.Setenv(sshStrictVar, "")
			t.Setenv(sshLegacyCTRVar, "")
			t.Setenv(sshLegacyRSAVar, "")
			if mode == "CTR" {
				t.Setenv(sshLegacyCTRVar, allowedAddress)
			} else {
				t.Setenv(sshLegacyRSAVar, allowedAddress)
			}
			var authenticated atomic.Bool
			var accepted atomic.Bool
			serverConfig := &ssh.ServerConfig{PublicKeyCallback: func(ssh.ConnMetadata, ssh.PublicKey) (*ssh.Permissions, error) {
				authenticated.Store(true)
				return nil, nil
			}}
			if mode == "CTR" {
				serverConfig.Ciphers = []string{ssh.CipherAES128CTR}
				serverConfig.MACs = []string{ssh.HMACSHA256ETM}
			}
			serverConfig.AddHostKey(host)
			done := make(chan error, 1)
			go func() {
				raw, err := listener.Accept()
				if err != nil {
					done <- err
					return
				}
				defer raw.Close()
				accepted.Store(true)
				_ = raw.SetDeadline(time.Now().Add(5 * time.Second))
				conn, _, _, err := ssh.NewServerConn(raw, serverConfig)
				if err == nil {
					conn.Close()
				}
				done <- err
			}()
			source, err := NewGitSource(schema.ImportEntry{Src: "git::ssh://" + allowedAddress + "/repo//config.yaml"})
			if err != nil {
				t.Fatal(err)
			}
			clientConfig, err := source.gcOpts.Auth.(gitssh.AuthMethod).ClientConfig()
			if err != nil {
				t.Fatal(err)
			}
			err = clientConfig.HostKeyCallback(listener.Addr().String(), listener.Addr(), host.PublicKey())
			if err == nil || !strings.Contains(err.Error(), "differs from legacy compatibility endpoint") {
				t.Fatalf("host key callback: got %v, want endpoint mismatch", err)
			}
			err = source.Clone()
			listener.Close()
			<-done
			if err == nil || !strings.Contains(err.Error(), "differs from legacy compatibility endpoint") {
				t.Fatalf("got %v, want endpoint mismatch", err)
			}
			if authenticated.Load() {
				t.Fatal("authenticated to a different endpoint using a legacy exception")
			}
			if accepted.Load() {
				t.Fatal("connected to a different endpoint using a legacy exception")
			}
		})
	}
}

func testHostKey(t *testing.T) ssh.PublicKey {
	t.Helper()
	_, privateKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate host key: %v", err)
	}
	signer, err := ssh.NewSignerFromKey(privateKey)
	if err != nil {
		t.Fatalf("create host signer: %v", err)
	}
	return signer.PublicKey()
}

func writeKnownHosts(t *testing.T, host string, key ssh.PublicKey) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "known_hosts")
	if err := os.WriteFile(path, fmt.Appendf(nil, "%s %s\n", host, strings.TrimSpace(string(ssh.MarshalAuthorizedKey(key)))), 0600); err != nil {
		t.Fatalf("write known_hosts: %v", err)
	}
	return path
}

func TestHostKeyCallback(t *testing.T) {
	trustedKey := testHostKey(t)
	otherKey := testHostKey(t)
	knownHosts := writeKnownHosts(t, "[git.example.test]:2222", trustedKey)

	callback, err := hostKeyCallback(&SSHConfigAuth{Hostname: "git.example.test", Port: "2222", UserKnownHostsFile: knownHosts})
	if err != nil {
		t.Fatalf("hostKeyCallback: %v", err)
	}

	address := &net.TCPAddr{IP: net.ParseIP("192.0.2.10"), Port: 2222}
	if err := callback("git.example.test:2222", address, trustedKey); err != nil {
		t.Fatalf("trusted host key rejected: %v", err)
	}
	unknownErr := callback("unknown.example.test:2222", address, trustedKey)
	if unknownErr == nil {
		t.Fatal("unknown host key accepted")
	}
	if !strings.Contains(unknownErr.Error(), "SSH host-key verification failed for git.example.test:2222") || !strings.Contains(unknownErr.Error(), "known-hosts file") {
		t.Fatalf("unknown-host error lacks actionable effective endpoint context: %v", unknownErr)
	}
	var unknownKeyErr *knownhosts.KeyError
	if !errors.As(unknownErr, &unknownKeyErr) {
		t.Fatalf("unknown-host error did not retain the underlying knownhosts error: %v", unknownErr)
	}
	changedErr := callback("git.example.test:2222", address, otherKey)
	if changedErr == nil {
		t.Fatal("changed host key accepted")
	}
	if !strings.Contains(changedErr.Error(), "SSH host-key verification failed for git.example.test:2222") || !strings.Contains(changedErr.Error(), "known-hosts file") {
		t.Fatalf("changed-key error lacks actionable effective endpoint context: %v", changedErr)
	}
	var changedKeyErr *knownhosts.KeyError
	if !errors.As(changedErr, &changedKeyErr) {
		t.Fatalf("changed-key error did not retain the underlying knownhosts error: %v", changedErr)
	}
}

func TestHostKeyCallbackSupportsHashedKnownHost(t *testing.T) {
	trustedKey := testHostKey(t)
	knownHosts := writeKnownHosts(t, knownhosts.HashHostname("git.example.test"), trustedKey)
	callback, err := hostKeyCallback(&SSHConfigAuth{Hostname: "git.example.test", UserKnownHostsFile: knownHosts})
	if err != nil {
		t.Fatalf("hostKeyCallback: %v", err)
	}
	if err := callback("git.example.test:22", &net.TCPAddr{IP: net.ParseIP("192.0.2.10"), Port: 22}, trustedKey); err != nil {
		t.Fatalf("hashed known-host entry rejected: %v", err)
	}
}

func TestKnownHostsFilesPrefersConfiguredUserFile(t *testing.T) {
	configured := filepath.Join(t.TempDir(), "custom_known_hosts")
	if err := os.WriteFile(configured, []byte("# test\n"), 0600); err != nil {
		t.Fatalf("write configured known_hosts: %v", err)
	}
	paths := knownHostsFiles(&SSHConfigAuth{UserKnownHostsFile: configured})
	if len(paths) == 0 || paths[0] != configured {
		t.Fatalf("configured known-host file was not selected first: %v", paths)
	}
}

func TestKnownHostsFilesUsesDefaultUserFile(t *testing.T) {
	home := t.TempDir()
	sshDir := filepath.Join(home, ".ssh")
	if err := os.Mkdir(sshDir, 0700); err != nil {
		t.Fatalf("create .ssh directory: %v", err)
	}
	defaultFile := filepath.Join(sshDir, "known_hosts")
	if err := os.WriteFile(defaultFile, []byte("# test\n"), 0600); err != nil {
		t.Fatalf("write default known_hosts: %v", err)
	}
	t.Setenv("HOME", home)
	if runtime.GOOS == "windows" {
		t.Setenv("USERPROFILE", home)
	}
	paths := knownHostsFiles(&SSHConfigAuth{})
	if len(paths) == 0 || paths[0] != defaultFile {
		t.Fatalf("default known-host file was not selected first: %v", paths)
	}
}

func TestHostKeyCallbackFailsWithoutTrustSource(t *testing.T) {
	_, err := hostKeyCallback(&SSHConfigAuth{Hostname: "git.example.test", UserKnownHostsFile: filepath.Join(t.TempDir(), "missing")})
	if err == nil || !strings.Contains(err.Error(), "configured UserKnownHostsFile") {
		t.Fatalf("expected configured missing known-hosts error, got %v", err)
	}
}

func TestHostKeyCallbackAllowsExplicitInsecureOptOutAndWarns(t *testing.T) {
	t.Setenv(sshStrictVar, "")
	var logs bytes.Buffer
	previous := logrus.StandardLogger().Out
	logrus.SetOutput(&logs)
	t.Cleanup(func() { logrus.SetOutput(previous) })

	callback, err := hostKeyCallback(&SSHConfigAuth{Hostname: "git.example.test", StrictHostKeyChecking: "no"})
	if err != nil {
		t.Fatalf("hostKeyCallback: %v", err)
	}
	if err := callback("unknown.example.test:22", &net.TCPAddr{IP: net.ParseIP("192.0.2.10"), Port: 22}, testHostKey(t)); err != nil {
		t.Fatalf("explicit insecure opt-out rejected a host: %v", err)
	}
	if !strings.Contains(logs.String(), "host-key verification is disabled") {
		t.Fatalf("expected insecure host-key warning, got %q", logs.String())
	}
}

func TestGitSSHTransportPolicy(t *testing.T) {
	host, err := ssh.NewSignerFromKey(newEd25519Key(t))
	if err != nil {
		t.Fatal(err)
	}
	identityKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	identity, err := ssh.MarshalPrivateKey(identityKey, "")
	if err != nil {
		t.Fatal(err)
	}
	identityPath := filepath.Join(t.TempDir(), "identity")
	if err := os.WriteFile(identityPath, pem.EncodeToMemory(identity), 0600); err != nil {
		t.Fatal(err)
	}
	weakKey, err := rsa.GenerateKey(rand.Reader, 1024)
	if err != nil {
		t.Fatal(err)
	}
	weakHost, err := ssh.NewSignerFromKey(weakKey)
	if err != nil {
		t.Fatal(err)
	}
	weakIdentity, err := ssh.MarshalPrivateKey(weakKey, "")
	if err != nil {
		t.Fatal(err)
	}
	weakIdentityPath := filepath.Join(t.TempDir(), "identity")
	if err := os.WriteFile(weakIdentityPath, pem.EncodeToMemory(weakIdentity), 0600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, cipher, mac, kex   string
		allow, strict, wrongPort bool
		skipTrust, connect       bool
		sha1Auth                 bool
		weakHost, weakIdentity   bool
		allowRSA, sourceReject   bool
		hostReject               bool
	}{
		{name: "default ephemeral AEAD", cipher: ssh.CipherAES128GCM, connect: true},
		{name: "CTR rejected by default", cipher: ssh.CipherAES128CTR, mac: ssh.HMACSHA256ETM},
		{name: "allowlisted CTR with EtM", cipher: ssh.CipherAES128CTR, mac: ssh.HMACSHA256ETM, allow: true, connect: true},
		{name: "allowlist does not cover other ports", cipher: ssh.CipherAES128CTR, mac: ssh.HMACSHA256ETM, allow: true, wrongPort: true},
		{name: "strict disables allowlist", cipher: ssh.CipherAES128CTR, mac: ssh.HMACSHA256ETM, allow: true, strict: true},
		{name: "strict rejects skipped host verification", cipher: ssh.CipherAES128GCM, strict: true, skipTrust: true},
		{name: "compatibility requires host verification", cipher: ssh.CipherAES128CTR, mac: ssh.HMACSHA256ETM, allow: true, skipTrust: true},
		{name: "CTR without EtM rejected", cipher: ssh.CipherAES128CTR, mac: ssh.HMACSHA256, allow: true},
		{name: "SHA-1 key exchange rejected", cipher: ssh.CipherAES128GCM, kex: ssh.InsecureKeyExchangeDH14SHA1},
		{name: "RSA identity does not fall back to SHA-1", cipher: ssh.CipherAES128GCM, sha1Auth: true},
		{name: "weak host rejected by default", cipher: ssh.CipherAES128GCM, weakHost: true, hostReject: true},
		{name: "weak identity rejected by default", weakIdentity: true, sourceReject: true},
		{name: "allowlisted weak host and identity", cipher: ssh.CipherAES128GCM, weakHost: true, weakIdentity: true, allowRSA: true, connect: true},
		{name: "RSA allowlist does not cover other ports", weakIdentity: true, allowRSA: true, wrongPort: true, sourceReject: true},
		{name: "strict disables RSA allowlist", weakIdentity: true, allowRSA: true, strict: true, sourceReject: true},
		{name: "RSA compatibility requires host verification", allowRSA: true, skipTrust: true},
		{name: "RSA compatibility retains SHA-2", cipher: ssh.CipherAES128GCM, weakIdentity: true, allowRSA: true, sha1Auth: true},
		{name: "RSA compatibility does not enable CTR", cipher: ssh.CipherAES128CTR, mac: ssh.HMACSHA256ETM, allowRSA: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			listener, err := net.Listen("tcp4", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = listener.Close() })
			address := listener.Addr().String()
			_, port, err := net.SplitHostPort(address)
			if err != nil {
				t.Fatal(err)
			}
			selectedHost := host
			if tc.weakHost {
				selectedHost = weakHost
			}
			selectedIdentityPath := identityPath
			if tc.weakIdentity {
				selectedIdentityPath = weakIdentityPath
			}
			knownHosts := writeKnownHosts(t, knownhosts.Normalize(address), selectedHost.PublicKey())
			check := "yes"
			if tc.skipTrust {
				check = "no"
			}
			configPath := filepath.Join(t.TempDir(), "config")
			text := fmt.Sprintf("Host test-alias\n  Hostname 127.0.0.1\n  Port %s\n  IdentityFile %q\n  UserKnownHostsFile %q\n  StrictHostKeyChecking %s\n", port, selectedIdentityPath, knownHosts, check)
			if err := os.WriteFile(configPath, []byte(text), 0600); err != nil {
				t.Fatal(err)
			}
			t.Setenv(GitSshCommandVar, fmt.Sprintf("ssh -F %q", configPath))
			t.Setenv(GitSshPassphrase, "")
			if err := os.Unsetenv(GitSshPassphrase); err != nil {
				t.Fatal(err)
			}
			t.Setenv(sshStrictVar, fmt.Sprint(tc.strict))
			t.Setenv(sshLegacyCTRVar, "")
			t.Setenv(sshLegacyRSAVar, "")
			if tc.allowRSA {
				allowed := address
				if tc.wrongPort {
					allowed = "127.0.0.1:1"
				}
				t.Setenv(sshLegacyRSAVar, allowed)
			}
			if tc.allow {
				allowed := address
				if tc.wrongPort {
					allowed = "127.0.0.1:1"
				}
				t.Setenv(sshLegacyCTRVar, allowed)
			}
			source, err := NewGitSource(schema.ImportEntry{Src: "git::ssh://test-alias/repo//config.yaml"})
			if tc.sourceReject {
				if !errors.Is(err, ErrGitOperation) || !strings.Contains(err.Error(), "2048 bits") {
					t.Fatalf("got %v, want RSA minimum size failure", err)
				}
				return
			}
			if tc.skipTrust {
				if err == nil {
					t.Fatal("allowed host verification bypass")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			clientConfig, err := source.gcOpts.Auth.(gitssh.AuthMethod).ClientConfig()
			if err != nil {
				t.Fatal(err)
			}
			if tc.kex == "" {
				tc.kex = ssh.KeyExchangeCurve25519
			}
			authAlgorithm := ssh.KeyAlgoRSASHA256
			if tc.sha1Auth {
				authAlgorithm = ssh.KeyAlgoRSA
			}
			serverConfig := &ssh.ServerConfig{
				PublicKeyAuthAlgorithms: []string{authAlgorithm},
				PublicKeyCallback: func(ssh.ConnMetadata, ssh.PublicKey) (*ssh.Permissions, error) {
					return nil, nil
				},
				Config: ssh.Config{
					KeyExchanges: []string{tc.kex},
					Ciphers:      []string{tc.cipher},
					MACs:         []string{tc.mac},
				},
			}
			serverConfig.AddHostKey(selectedHost)
			done := make(chan error, 1)
			go func() {
				raw, err := listener.Accept()
				if err != nil {
					done <- err
					return
				}
				defer raw.Close()
				_ = raw.SetDeadline(time.Now().Add(5 * time.Second))
				conn, _, _, err := ssh.NewServerConn(raw, serverConfig)
				if err == nil {
					defer conn.Close()
				}
				done <- err
			}()
			raw, err := net.DialTimeout("tcp", address, 5*time.Second)
			if err != nil {
				t.Fatal(err)
			}
			defer raw.Close()
			_ = raw.SetDeadline(time.Now().Add(5 * time.Second))
			conn, _, _, err := ssh.NewClientConn(raw, address, clientConfig)
			serverErr := <-done
			if tc.hostReject {
				if !errors.Is(err, ErrGitOperation) || !strings.Contains(err.Error(), "2048 bits") {
					t.Fatalf("got %v, want RSA minimum size failure", err)
				}
				return
			}
			if tc.sha1Auth {
				if err == nil || !strings.Contains(err.Error(), "no common public key signature algorithm") {
					t.Fatalf("got %v, want RSA-SHA2 authentication failure", err)
				}
				return
			}
			if !tc.connect {
				var noMatch *ssh.AlgorithmNegotiationError
				if !errors.As(err, &noMatch) {
					t.Fatalf("got %v, want algorithm negotiation failure", err)
				}
				return
			}
			if err != nil || serverErr != nil {
				t.Fatalf("client: %v; server: %v", err, serverErr)
			}
			defer conn.Close()
			algorithms := conn.(ssh.AlgorithmsConnMetadata).Algorithms()
			if algorithms.KeyExchange != tc.kex || algorithms.Read.Cipher != tc.cipher || algorithms.Write.Cipher != tc.cipher ||
				(tc.mac != "" && (algorithms.Read.MAC != tc.mac || algorithms.Write.MAC != tc.mac)) {
				t.Fatalf("unexpected negotiated algorithms: %+v", algorithms)
			}
		})
	}
}

func newEd25519Key(t *testing.T) ed25519.PrivateKey {
	t.Helper()
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return key
}

func TestSSHRejectsWeakRSAHostKeyEvenIfTrusted(t *testing.T) {
	t.Setenv(sshStrictVar, "")
	t.Setenv(sshLegacyRSAVar, "")
	key, err := rsa.GenerateKey(rand.Reader, 1024)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(key)
	if err != nil {
		t.Fatal(err)
	}
	const host = "git.example.test"
	knownHosts := writeKnownHosts(t, host, signer.PublicKey())
	for _, checking := range []string{"yes", "no"} {
		callback, err := hostKeyCallback(&SSHConfigAuth{Hostname: host, UserKnownHostsFile: knownHosts, StrictHostKeyChecking: checking})
		if err != nil {
			t.Fatal(err)
		}
		err = callback(host+":22", &net.TCPAddr{IP: net.IPv4(192, 0, 2, 1), Port: 22}, signer.PublicKey())
		if err == nil || !strings.Contains(err.Error(), "2048 bits") {
			t.Fatalf("StrictHostKeyChecking %s: got %v, want a minimum RSA key size error", checking, err)
		}
	}
}

func TestSSHLegacyRSAEndpointPolicy(t *testing.T) {
	weakKey, err := rsa.GenerateKey(rand.Reader, 1024)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(weakKey)
	if err != nil {
		t.Fatal(err)
	}
	otherKey := testHostKey(t)
	for _, tc := range []struct {
		name, host, port, allowlist string
		strict, allowed, invalid    bool
	}{
		{name: "unset", host: "git.example.test"},
		{name: "exact default port", host: "git.example.test", allowlist: "git.example.test:22", allowed: true},
		{name: "wrong host", host: "other.example.test", allowlist: "git.example.test:22"},
		{name: "wrong port", host: "git.example.test", port: "2222", allowlist: "git.example.test:22"},
		{name: "comma separated IPv6", host: "::1", port: "2222", allowlist: "git.example.test:22, [::1]:2222", allowed: true},
		{name: "strict overrides", host: "git.example.test", allowlist: "git.example.test:22", strict: true},
		{name: "wildcard rejected", host: "git.example.test", allowlist: "*.example.test:22", invalid: true},
		{name: "boolean rejected", host: "git.example.test", allowlist: "true", invalid: true},
		{name: "malformed trailing entry", host: "git.example.test", allowlist: "git.example.test:22,invalid", invalid: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(sshStrictVar, fmt.Sprint(tc.strict))
			t.Setenv(sshLegacyRSAVar, tc.allowlist)
			port := tc.port
			if port == "" {
				port = "22"
			}
			address := net.JoinHostPort(tc.host, port)
			knownHosts := writeKnownHosts(t, knownhosts.Normalize(address), signer.PublicKey())
			var logs bytes.Buffer
			previous := logrus.StandardLogger().Out
			logrus.SetOutput(&logs)
			t.Cleanup(func() { logrus.SetOutput(previous) })
			callback, err := hostKeyCallback(&SSHConfigAuth{Hostname: tc.host, Port: tc.port, UserKnownHostsFile: knownHosts})
			if tc.invalid {
				if !errors.Is(err, ErrGitOperation) || !strings.Contains(err.Error(), sshLegacyRSAVar) {
					t.Fatalf("got %v, want invalid RSA allowlist error", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			remote := &net.TCPAddr{IP: net.IPv4(192, 0, 2, 1), Port: 22}
			err = callback(address, remote, signer.PublicKey())
			if tc.allowed {
				if err != nil {
					t.Fatalf("allowlisted key rejected: %v", err)
				}
				if !strings.Contains(logs.String(), "SSH RSA keys below 2048 bits are permitted for "+address) {
					t.Fatalf("missing endpoint-specific warning: %s", logs.String())
				}
				if err := callback(address, remote, otherKey); err == nil {
					t.Fatal("RSA exception bypassed known-host verification")
				}
			} else if !errors.Is(err, ErrGitOperation) || !strings.Contains(err.Error(), "2048 bits") {
				t.Fatalf("got %v, want RSA minimum size failure", err)
			}
		})
	}
}

func TestSSHLegacyRSACertificatePolicy(t *testing.T) {
	weakKey, err := rsa.GenerateKey(rand.Reader, 1024)
	if err != nil {
		t.Fatal(err)
	}
	weakSigner, err := ssh.NewSignerFromKey(weakKey)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name      string
		key, ca   ssh.PublicKey
		signature string
		allow, ok bool
	}{
		{name: "weak host default", key: weakSigner.PublicKey(), ca: testHostKey(t), signature: ssh.KeyAlgoED25519},
		{name: "weak host accepted", key: weakSigner.PublicKey(), ca: testHostKey(t), signature: ssh.KeyAlgoED25519, allow: true, ok: true},
		{name: "weak CA default", key: testHostKey(t), ca: weakSigner.PublicKey(), signature: ssh.KeyAlgoRSASHA256},
		{name: "weak CA accepted", key: testHostKey(t), ca: weakSigner.PublicKey(), signature: ssh.KeyAlgoRSASHA256, allow: true, ok: true},
		{name: "SHA-1 still rejected", key: testHostKey(t), ca: weakSigner.PublicKey(), signature: ssh.KeyAlgoRSA, allow: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cert := &ssh.Certificate{Key: tc.key, SignatureKey: tc.ca, Signature: &ssh.Signature{Format: tc.signature}}
			err := checkSSHKey(cert, tc.allow)
			if tc.ok && err != nil {
				t.Fatalf("allowlisted certificate rejected: %v", err)
			}
			if !tc.ok && !errors.Is(err, ErrGitOperation) {
				t.Fatalf("got %v, want certificate policy rejection", err)
			}
		})
	}
}

func TestSSHTrustOptionsPropagateFromConfigAndCommand(t *testing.T) {
	configured := filepath.Join(t.TempDir(), "known_hosts")
	sshFile, err := ssh_config.Decode(strings.NewReader(fmt.Sprintf(`Host alias
  Hostname effective.example.test
  Port 2200
  UserKnownHostsFile %s
  StrictHostKeyChecking yes
`, configured)))
	if err != nil {
		t.Fatalf("decode SSH config: %v", err)
	}
	commandPath := strings.ReplaceAll(configured, `\`, `\\`)
	t.Setenv(GitSshCommandVar, fmt.Sprintf("ssh -o UserKnownHostsFile=%s -o StrictHostKeyChecking=no -o Port=2222", commandPath))
	command := parseGitSshCommandEnv()
	if err := processSSHConfig(sshFile, command, "alias"); err != nil {
		t.Fatalf("process SSH config: %v", err)
	}
	if command.Hostname != "effective.example.test" || command.Port != "2222" || command.UserKnownHostsFile != configured || command.StrictHostKeyChecking != "no" {
		t.Fatalf("unexpected effective SSH config: %+v", command)
	}
}

func TestGitSSHCommandPreservesRepeatedQuotedKnownHostsOptions(t *testing.T) {
	t.Setenv(GitSshCommandVar, `ssh -o UserKnownHostsFile="/tmp/first known_hosts" -o UserKnownHostsFile="/tmp/second known_hosts"`)
	config := parseGitSshCommandEnv()
	want := []string{"/tmp/first known_hosts", "/tmp/second known_hosts"}
	if !reflect.DeepEqual(config.UserKnownHostsFiles, want) {
		t.Fatalf("UserKnownHostsFiles = %q, want %q", config.UserKnownHostsFiles, want)
	}
}

func TestGitSSHCommandPreservesGlobalKnownHostsOptions(t *testing.T) {
	t.Setenv(GitSshCommandVar, `ssh -o GlobalKnownHostsFile="/tmp/first global" -oGlobalKnownHostsFile="/tmp/second global"`)
	config := parseGitSshCommandEnv()
	want := []string{"/tmp/first global", "/tmp/second global"}
	if !reflect.DeepEqual(config.SystemKnownHostsFiles, want) {
		t.Fatalf("SystemKnownHostsFiles = %q, want %q", config.SystemKnownHostsFiles, want)
	}
	if config.SystemKnownHostsFile != want[0] {
		t.Fatalf("SystemKnownHostsFile = %q, want %q", config.SystemKnownHostsFile, want[0])
	}

	fileConfig, err := ssh_config.Decode(strings.NewReader("Host alias\n  GlobalKnownHostsFile /file/global\n"))
	if err != nil {
		t.Fatalf("decode SSH config: %v", err)
	}
	if err := processSSHConfig(fileConfig, config, "alias"); err != nil {
		t.Fatalf("process SSH config: %v", err)
	}
	if !reflect.DeepEqual(config.SystemKnownHostsFiles, want) || config.SystemKnownHostsFile != want[0] {
		t.Fatalf("file config overrode command global known-hosts values: %+v", config)
	}
}

func TestKnownHostsFilesPreservesQuotedAndMultiplePaths(t *testing.T) {
	directory := t.TempDir()
	first := filepath.Join(directory, "first known hosts")
	second := filepath.Join(directory, "second known hosts")
	for _, path := range []string{first, second} {
		if err := os.WriteFile(path, []byte("# test\n"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	paths := knownHostsFiles(&SSHConfigAuth{UserKnownHostsFile: fmt.Sprintf(`"%s" "%s"`, first, second)})
	if len(paths) < 2 || paths[0] != first || paths[1] != second {
		t.Fatalf("quoted known-host paths were not preserved: %v", paths)
	}
}

func TestKnownHostsFilesUsesInjectablePlatformDefaults(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ssh_known_hosts")
	if err := os.WriteFile(path, []byte("# test\n"), 0600); err != nil {
		t.Fatal(err)
	}
	previous := platformDefaultKnownHostsFiles
	platformDefaultKnownHostsFiles = func() []string { return []string{path} }
	t.Cleanup(func() { platformDefaultKnownHostsFiles = previous })
	paths := knownHostsFiles(&SSHConfigAuth{})
	if len(paths) == 0 || paths[len(paths)-1] != path {
		t.Fatalf("injected platform known-host default was not selected: %v", paths)
	}
}

func TestConfiguredKnownHostsFailureDoesNotFallBackToDefaults(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "missing-known-hosts")
	fallback := filepath.Join(t.TempDir(), "fallback-known-hosts")
	if err := os.WriteFile(fallback, []byte("# fallback\n"), 0600); err != nil {
		t.Fatalf("write fallback known_hosts: %v", err)
	}
	_, err := hostKeyCallback(&SSHConfigAuth{Hostname: "git.example.test", UserKnownHostsFile: missing, SystemKnownHostsFile: fallback})
	if err == nil || !strings.Contains(err.Error(), missing) {
		t.Fatalf("expected explicit trust-source failure, got %v", err)
	}
}

func TestProcessSSHConfigPreservesIncludedKnownHostsPaths(t *testing.T) {
	directory := t.TempDir()
	userPaths := []string{
		filepath.Join(directory, "quoted user"),
		filepath.Join(directory, "escaped user"),
		filepath.Join(directory, "user-three"),
		filepath.Join(directory, "user-four"),
		filepath.Join(directory, "mixed quoted user"),
		filepath.Join(directory, "user-six"),
		filepath.Join(directory, "user-seven"),
		filepath.Join(directory, "middle quoted user"),
		filepath.Join(directory, "user-nine"),
	}
	globalPaths := []string{
		filepath.Join(directory, "quoted global"),
		filepath.Join(directory, "escaped global"),
		filepath.Join(directory, "global-three"),
		filepath.Join(directory, "global-four"),
	}
	for _, path := range append(append([]string{}, userPaths...), globalPaths...) {
		if err := os.WriteFile(path, []byte("# test\n"), 0600); err != nil {
			t.Fatalf("write known-hosts fixture: %v", err)
		}
	}

	includedPath := filepath.Join(directory, "included-ssh-config")
	includedConfig := fmt.Sprintf(`Host alias
  UserKnownHostsFile "%s"
  UserKnownHostsFile %s
  UserKnownHostsFile %s %s
  UserKnownHostsFile "%s" %s
  UserKnownHostsFile %s "%s" %s
  GlobalKnownHostsFile "%s"
  GlobalKnownHostsFile %s
  GlobalKnownHostsFile %s %s
`, userPaths[0], strings.ReplaceAll(userPaths[1], " ", `\ `), userPaths[2], userPaths[3], userPaths[4], userPaths[5], userPaths[6], userPaths[7], userPaths[8], globalPaths[0], strings.ReplaceAll(globalPaths[1], " ", `\ `), globalPaths[2], globalPaths[3])
	if err := os.WriteFile(includedPath, []byte(includedConfig), 0600); err != nil {
		t.Fatalf("write included SSH config: %v", err)
	}
	fileConfig, err := ssh_config.Decode(strings.NewReader("Include " + includedPath + "\n"))
	if err != nil {
		t.Fatalf("decode SSH config: %v", err)
	}

	config := &SSHConfigAuth{}
	if err := processSSHConfig(fileConfig, config, "alias"); err != nil {
		t.Fatalf("process SSH config: %v", err)
	}
	if !reflect.DeepEqual(config.UserKnownHostsFiles, userPaths) || config.UserKnownHostsFile != userPaths[0] {
		t.Fatalf("unexpected included user known-hosts config: %+v", config)
	}
	if !reflect.DeepEqual(config.SystemKnownHostsFiles, globalPaths) || config.SystemKnownHostsFile != globalPaths[0] {
		t.Fatalf("unexpected included global known-hosts config: %+v", config)
	}
}

func TestProcessSSHConfigPreservesIncludedQuotedWindowsPath(t *testing.T) {
	includedPath := filepath.Join(t.TempDir(), "included-ssh-config")
	if err := os.WriteFile(includedPath, []byte("Host alias\n  GlobalKnownHostsFile \"C:\\ProgramData\\ssh\\known hosts\"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	fileConfig, err := ssh_config.Decode(strings.NewReader("Include " + includedPath + "\n"))
	if err != nil {
		t.Fatal(err)
	}

	config := &SSHConfigAuth{}
	if err := processSSHConfig(fileConfig, config, "alias"); err != nil {
		t.Fatal(err)
	}
	if want := []string{`C:\ProgramData\ssh\known hosts`}; !reflect.DeepEqual(config.SystemKnownHostsFiles, want) {
		t.Fatalf("SystemKnownHostsFiles = %q, want %q", config.SystemKnownHostsFiles, want)
	}
}

func TestSplitSSHConfigPathsPreservesDollarExpressions(t *testing.T) {
	t.Setenv("EIRCTL_REVIEW_PROBE", "expanded")
	paths, ok := splitSSHConfigPaths(`/tmp/$EIRCTL_REVIEW_PROBE/known_hosts`)
	if !ok {
		t.Fatal("splitSSHConfigPaths returned false")
	}
	if want := []string{`/tmp/$EIRCTL_REVIEW_PROBE/known_hosts`}; !reflect.DeepEqual(paths, want) {
		t.Fatalf("splitSSHConfigPaths() = %q, want %q", paths, want)
	}
}

func TestSplitIncludedSSHConfigPathsPreservesPlatformPaths(t *testing.T) {
	tests := map[string]struct {
		value string
		want  []string
	}{
		"Windows drive path": {
			value: `C:\ProgramData\ssh\known_hosts`,
			want:  []string{`C:\ProgramData\ssh\known_hosts`},
		},
		"UNC path": {
			value: `\\server\share\known_hosts`,
			want:  []string{`\\server\share\known_hosts`},
		},
		"quoted Windows and UNC paths": {
			value: `"C:\ProgramData\ssh\known hosts" \\server\share\known_hosts`,
			want:  []string{`C:\ProgramData\ssh\known hosts`, `\\server\share\known_hosts`},
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			got, err := splitIncludedSSHConfigPaths(test.value)
			if err != nil {
				t.Fatalf("split included SSH paths: %v", err)
			}
			if !reflect.DeepEqual(got, test.want) {
				t.Fatalf("splitIncludedSSHConfigPaths(%q) = %q, want %q", test.value, got, test.want)
			}
		})
	}
}

func sshMergeTestFileConfig(t *testing.T) *ssh_config.Config {
	t.Helper()
	fileConfig, err := ssh_config.Decode(strings.NewReader(`Host alias
  Hostname file.example.test
  Port 2200
  User file-user
  IdentityFile /file/identity
  UserKnownHostsFile "/file/user one" /file/user\ two
  UserKnownHostsFile /file/user-three
  GlobalKnownHostsFile "C:\ProgramData\ssh\system one" /file/system\ two
  GlobalKnownHostsFile /file/system-three
  GlobalKnownHostsFile \\server\share\known_hosts
  StrictHostKeyChecking yes
`))
	if err != nil {
		t.Fatalf("decode SSH config: %v", err)
	}
	return fileConfig
}

func TestProcessSSHConfigUsesFileValuesAndLegacyFirstEntries(t *testing.T) {
	config := &SSHConfigAuth{}
	if err := processSSHConfig(sshMergeTestFileConfig(t), config, "alias"); err != nil {
		t.Fatalf("process SSH config: %v", err)
	}
	if config.Port != "2200" || config.User != "file-user" || config.Hostname != "file.example.test" || config.IdentityFile != "/file/identity" || config.StrictHostKeyChecking != "yes" {
		t.Fatalf("unexpected file-derived scalar config: %+v", config)
	}
	if want := []string{"/file/user one", "/file/user two", "/file/user-three"}; !reflect.DeepEqual(config.UserKnownHostsFiles, want) || config.UserKnownHostsFile != want[0] {
		t.Fatalf("unexpected user known-hosts config: %+v", config)
	}
	if want := []string{`C:\ProgramData\ssh\system one`, "/file/system two", "/file/system-three", `\\server\share\known_hosts`}; !reflect.DeepEqual(config.SystemKnownHostsFiles, want) || config.SystemKnownHostsFile != want[0] {
		t.Fatalf("unexpected system known-hosts config: %+v", config)
	}
}

func TestProcessSSHConfigUsesDefaults(t *testing.T) {
	config := &SSHConfigAuth{}
	if err := processSSHConfig(&ssh_config.Config{}, config, "requested.example.test"); err != nil {
		t.Fatalf("process empty SSH config: %v", err)
	}
	if config.Port != "22" || config.User != "git" || config.Hostname != "requested.example.test" {
		t.Fatalf("unexpected default config: %+v", config)
	}
}

func TestProcessSSHConfigPreservesCommandPrecedence(t *testing.T) {
	config := &SSHConfigAuth{
		Hostname:              "command.example.test",
		Port:                  "2222",
		User:                  "command-user",
		IdentityFile:          "/command/identity",
		UserKnownHostsFile:    "/command/user",
		UserKnownHostsFiles:   []string{"/command/user", "/command/user-two"},
		SystemKnownHostsFile:  "/command/system",
		SystemKnownHostsFiles: []string{"/command/system", "/command/system-two"},
		StrictHostKeyChecking: "no",
	}
	if err := processSSHConfig(sshMergeTestFileConfig(t), config, "alias"); err != nil {
		t.Fatalf("process SSH config: %v", err)
	}
	if config.Hostname != "command.example.test" || config.Port != "2222" || config.User != "command-user" || config.IdentityFile != "/command/identity" || config.StrictHostKeyChecking != "no" {
		t.Fatalf("file config overrode command scalar values: %+v", config)
	}
	if want := []string{"/command/user", "/command/user-two"}; !reflect.DeepEqual(config.UserKnownHostsFiles, want) || config.UserKnownHostsFile != want[0] {
		t.Fatalf("file config overrode command user known-hosts values: %+v", config)
	}
	if want := []string{"/command/system", "/command/system-two"}; !reflect.DeepEqual(config.SystemKnownHostsFiles, want) || config.SystemKnownHostsFile != want[0] {
		t.Fatalf("file config overrode command system known-hosts values: %+v", config)
	}
}
