package config

import (
	"bytes"
	"crypto/rsa"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"

	"github.com/Ensono/eirctl/internal/schema"
	"github.com/Ensono/eirctl/internal/securehttp"
	"github.com/Ensono/eirctl/internal/utils"
	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/go-git/go-git/v5/plumbing/transport"
	gitclient "github.com/go-git/go-git/v5/plumbing/transport/client"
	githttp "github.com/go-git/go-git/v5/plumbing/transport/http"
	gitssh "github.com/go-git/go-git/v5/plumbing/transport/ssh"
	"github.com/go-git/go-git/v5/storage/memory"
	"github.com/kevinburke/ssh_config"
	"github.com/sirupsen/logrus"
	"github.com/spf13/pflag"
	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
	"gopkg.in/yaml.v3"
	"mvdan.cc/sh/v3/shell"
)

const (
	gitPrefix        string = "git::"
	gitPathSplitter  string = "//"
	remoteRef        string = "origin"
	GitSshCommandVar string = "GIT_SSH_COMMAND"
	GitSshPassphrase string = "GIT_SSH_PASSPHRASE"
	sshLegacyCTRVar         = "EIRCTL_SSH_LEGACY_CTR"
	sshLegacyRSAVar         = "EIRCTL_SSH_LEGACY_RSA"
	sshStrictVar            = "EIRCTL_SSH_STRICT"
)

func init() {
	// go-git v5 selects HTTPS transports through its process-wide registry.
	gitclient.InstallProtocol("https", githttp.NewClient(securehttp.NewClient()))
}

var (
	// GitRegExp must begin with git::
	// must include a protocol to use such as ssh, https, http or file
	// can optionally include a user for ssh protocol
	// must have a repo url and path to file specified
	ErrIncorrectlyFormattedGit   = errors.New("incorrectly formatted git import")
	ErrGitTagBranchRevisionWrong = errors.New("tag or branch or revision was not found")
	ErrGitOperation              = errors.New("git operation failed")
)

type GitSource struct {
	SshConfig      *SSHConfigAuth
	repo           *git.Repository
	gcOpts         *git.CloneOptions
	yamlPath       string
	tag            string
	legacyEndpoint string
	// entry is the file or directory options struct to check out and store as a file or parse as a ConfigDefinition
	entry schema.ImportEntry
}

type SSHConfigAuth struct {
	IdentityFile string
	ConfigFile   string
	User         string
	Port         string
	Hostname     string
	// The legacy string fields preserve API compatibility. Effective selections
	// are stored as ordered slices so quoted paths and repeated directives retain
	// their original boundaries and precedence.
	UserKnownHostsFile    string
	SystemKnownHostsFile  string
	UserKnownHostsFiles   []string
	SystemKnownHostsFiles []string
	StrictHostKeyChecking string
}

func IsGit(raw string) bool {
	return strings.HasPrefix(raw, gitPrefix)
}

// NewGitSource converts an import string of type git
// to a parseable git clone and checkout object
func NewGitSource(entry schema.ImportEntry) (*GitSource, error) {
	gs := &GitSource{
		gcOpts: &git.CloneOptions{
			// specifically set this here so that later it is a known value
			RemoteName: remoteRef,
			Depth:      0,
		},
		entry: entry,
	}

	gitConn, err := ParseGitUrl(entry.Src)
	if err != nil {
		return nil, err
	}

	logrus.Tracef("loader_git.NewGitSource: Git Import Parts: %+v", gitConn)

	if gitConn.Scheme == "" || gitConn.Repo == "" || gitConn.YamlPath == "" {
		return gs, fmt.Errorf(" %w: import %s, must include a protocol, repo url, and path to file", ErrIncorrectlyFormattedGit, entry.Src)
	}

	switch gitConn.Scheme {
	case "ssh":
		// auth using ssh_config
		auth, err := gs.getGitSSHAuth(gitConn.url.Hostname(), gitConn.url.Port())
		if err != nil {
			return nil, err
		}
		if gitConn.User != "" {
			gs.SshConfig.User = gitConn.User
			auth.User = gitConn.User
		}
		gitConn.url.User = url.User(gs.SshConfig.User)
		gitConn.url.Host = net.JoinHostPort(gs.SshConfig.Hostname, gs.SshConfig.Port)
		gitConn.url.Path = gitConn.Repo
		gs.gcOpts.URL = gitConn.url.String()
		gs.gcOpts.Auth = auth
	case "https":
		if err := securehttp.RequireHTTPS(gitConn.url); err != nil {
			return nil, err
		}
		gs.gcOpts.URL = gitConn.url.String()
	case "http":
		return nil, securehttp.ErrHTTPSRequired
	case "file":
		path, err := gitFilePath(gitConn.url)
		if err != nil {
			return nil, err
		}
		gs.gcOpts.URL = path
	default:
		return nil, fmt.Errorf("must specify a protocol (ssh|https|file)\n%w", ErrIncorrectlyFormattedGit)
	}

	gs.yamlPath = gitConn.YamlPath
	gs.tag = gitConn.Tag

	return gs, nil
}

func gitFilePath(u *url.URL) (string, error) {
	path := strings.TrimPrefix(u.String(), "file://")
	endpoint, err := transport.NewEndpoint(path)
	if err != nil || endpoint.Protocol != "file" {
		return "", fmt.Errorf("%w: file Git imports require a local path", ErrIncorrectlyFormattedGit)
	}
	return path, nil
}

// Clone calls the git clone operation
func (gs *GitSource) Clone() (err error) {
	// go-git resolves SSH config again before dialing, including overriding ports.
	if gs.legacyEndpoint != "" && gitssh.DefaultSSHConfig != nil {
		host, port, err := net.SplitHostPort(gs.legacyEndpoint)
		if err != nil {
			return err
		}
		if resolvedHost := gitssh.DefaultSSHConfig.Get(host, "Hostname"); resolvedHost != "" {
			if resolvedPort := gitssh.DefaultSSHConfig.Get(host, "Port"); resolvedPort != "" {
				if n, err := strconv.Atoi(resolvedPort); err == nil {
					port = strconv.Itoa(n)
				}
			}
			resolvedAddress := net.JoinHostPort(resolvedHost, port)
			if !strings.EqualFold(resolvedAddress, gs.legacyEndpoint) {
				return fmt.Errorf("%w: SSH endpoint %s differs from legacy compatibility endpoint %s", ErrGitOperation, resolvedAddress, gs.legacyEndpoint)
			}
		}
	}
	if gs.repo, err = git.Clone(memory.NewStorage(), nil, gs.gcOpts); err != nil {
		return err
	}
	return nil
}

func (gs *GitSource) YamlPath() string {
	return gs.yamlPath
}

func (gs *GitSource) GitCheckoutStr() string {
	return gs.gcOpts.URL
}

func (gs *GitSource) Tag() string {
	return gs.tag
}

func (gs *GitSource) WithRepo(repo *git.Repository) {
	gs.repo = repo
}

func (gs *GitSource) File() (io.ReadCloser, error) {
	tree, err := gs.tree()
	if err != nil {
		return nil, fmt.Errorf("%w\nError: %v", ErrGitOperation, err)
	}

	logrus.Trace("loader_git.File: tree.File")
	file, err := tree.File(gs.yamlPath)
	if err != nil {
		return nil, fmt.Errorf("%w\nError: %v", ErrGitOperation, err)
	}

	logrus.Trace("loader_git.File: file.Reader")
	contents, err := file.Reader()
	if err != nil {
		return nil, fmt.Errorf("%w\nFailed to read: %v", ErrGitOperation, err)
	}
	return contents, nil
}

func (gs *GitSource) Config(writeImport func(entry schema.ImportEntry, content io.ReadCloser) error, cacheStore func(fullPath string, content io.Reader) error) (*ConfigDefinition, error) {

	contents, err := gs.File()
	if err != nil {
		return nil, err
	}
	defer contents.Close()

	content, err := readImportBytes(gs.entry, contents)
	if err != nil {
		return nil, err
	}
	if err := cacheStore(gs.entry.Src, bytes.NewReader(content)); err != nil {
		logrus.Debugf("failed to store (%s) in cache", gs.entry.Src)
	}

	if gs.entry.IsFileImport() {

		if err := writeImport(gs.entry, io.NopCloser(bytes.NewReader(content))); err != nil {
			return nil, err
		}
		return &ConfigDefinition{}, nil
	}

	cm := &ConfigDefinition{}

	if err := yaml.NewDecoder(bytes.NewReader(content)).Decode(cm); err != nil {
		return nil, err
	}
	return cm, nil
}

type GitConnection struct {
	User     string
	Scheme   string
	Host     string
	Repo     string
	YamlPath string
	Tag      string
	url      *url.URL
}

func ParseGitUrl(input string) (urlParts GitConnection, err error) {
	gitStripped := strings.Replace(input, gitPrefix, "", 1)

	splitterIndex := strings.LastIndex(gitStripped, gitPathSplitter)
	if splitterIndex == -1 {
		return GitConnection{}, fmt.Errorf("%w, must specify the '//' in the path to point to the specific file: %s", ErrIncorrectlyFormattedGit, input)
	}
	// take everything before the last occurrence of gitPathSplitter as the repo URL
	repoUrl, err := url.Parse(gitStripped[:splitterIndex])
	if err != nil {
		return GitConnection{}, err
	}
	// take everything after the last occurrence of gitPathSplitter as the path within the repository
	// use a temporary/discardable/dummy URL to parse the path and query parameters correctly
	pathUrl, err := url.Parse("https://dummy.io/" + gitStripped[splitterIndex+2:])
	if err != nil {
		return GitConnection{}, err
	}

	g := GitConnection{
		url:      repoUrl,
		User:     repoUrl.User.Username(),
		Scheme:   repoUrl.Scheme,
		Host:     repoUrl.Host,
		Repo:     strings.TrimPrefix(repoUrl.Path, "/"),
		YamlPath: strings.TrimPrefix(pathUrl.Path, "/"),
	}

	if pathUrl.Query()["ref"] != nil && len(pathUrl.Query()["ref"]) > 0 {
		g.Tag = pathUrl.Query()["ref"][0]
	}

	return g, nil
}

func SSHKeySigner(key []byte) (ssh.Signer, error) {
	return sshKeySigner(key, false)
}

func sshKeySigner(key []byte, allowLegacyRSA bool) (ssh.Signer, error) {
	var signer ssh.Signer
	var err error
	if passphrase, found := os.LookupEnv(GitSshPassphrase); found {
		if err := checkEncryptedSSHKeyFormat(key); err != nil {
			return nil, err
		}
		signer, err = ssh.ParsePrivateKeyWithPassphrase(key, []byte(passphrase))
	} else {
		signer, err = ssh.ParsePrivateKey(key)
	}
	if err != nil {
		return nil, fmt.Errorf("%w: failed to parse SSH identity: %v", ErrGitOperation, err)
	}
	if err := checkSSHKey(signer.PublicKey(), allowLegacyRSA); err != nil {
		return nil, fmt.Errorf("SSH identity: %w", err)
	}
	if signer.PublicKey().Type() == ssh.KeyAlgoRSA {
		algorithmSigner, ok := signer.(ssh.AlgorithmSigner)
		if !ok {
			return nil, fmt.Errorf("%w: SSH identity cannot sign with RSA-SHA2", ErrGitOperation)
		}
		return ssh.NewSignerWithAlgorithms(algorithmSigner, []string{ssh.KeyAlgoRSASHA512, ssh.KeyAlgoRSASHA256})
	}
	return signer, nil
}

func checkEncryptedSSHKeyFormat(key []byte) error {
	const magic = "openssh-key-v1\x00"
	block, _ := pem.Decode(key)
	if block == nil || block.Type != "OPENSSH PRIVATE KEY" || !bytes.HasPrefix(block.Bytes, []byte(magic)) {
		return fmt.Errorf("%w: encrypted SSH identities must use the OpenSSH private-key format", ErrGitOperation)
	}
	var header struct {
		Cipher string
		Rest   []byte `ssh:"rest"`
	}
	if err := ssh.Unmarshal(block.Bytes[len(magic):], &header); err != nil || header.Cipher != "aes256-ctr" {
		return fmt.Errorf("%w: encrypted OpenSSH identities must use aes256-ctr", ErrGitOperation)
	}
	return nil
}

func checkSSHKey(key ssh.PublicKey, allowLegacyRSA bool) error {
	if cert, ok := key.(*ssh.Certificate); ok {
		if cert.Signature == nil {
			return fmt.Errorf("%w: SSH certificate lacks a signature", ErrGitOperation)
		}
		switch cert.Signature.Format {
		case ssh.KeyAlgoRSASHA256, ssh.KeyAlgoRSASHA512, ssh.KeyAlgoED25519,
			ssh.KeyAlgoECDSA256, ssh.KeyAlgoECDSA384, ssh.KeyAlgoECDSA521:
		default:
			return fmt.Errorf("%w: unsupported SSH certificate signature algorithm %q", ErrGitOperation, cert.Signature.Format)
		}
		if err := checkPlainSSHKey(cert.SignatureKey, allowLegacyRSA); err != nil {
			return fmt.Errorf("SSH certificate authority: %w", err)
		}
		key = cert.Key
	}
	return checkPlainSSHKey(key, allowLegacyRSA)
}

func checkPlainSSHKey(key ssh.PublicKey, allowLegacyRSA bool) error {
	if key == nil {
		return fmt.Errorf("%w: missing SSH key", ErrGitOperation)
	}
	switch key.Type() {
	case ssh.KeyAlgoRSA:
		if public, ok := key.(ssh.CryptoPublicKey); ok {
			if rsaKey, ok := public.CryptoPublicKey().(*rsa.PublicKey); ok && (rsaKey.N.BitLen() >= 2048 || allowLegacyRSA) {
				return nil
			}
		}
		return fmt.Errorf("%w: SSH RSA keys must be at least 2048 bits; rotate to Ed25519 or RSA 2048+", ErrGitOperation)
	case ssh.KeyAlgoED25519, ssh.KeyAlgoECDSA256, ssh.KeyAlgoECDSA384, ssh.KeyAlgoECDSA521:
		return nil
	default:
		return fmt.Errorf("%w: unsupported SSH key type %q", ErrGitOperation, key.Type())
	}
}

type getCommitFunc func(r *git.Repository, tag string) (*object.Commit, error)

var getCommitFuncFallback []getCommitFunc = []getCommitFunc{
	func(r *git.Repository, tag string) (*object.Commit, error) {
		rev, err := r.ResolveRevision(plumbing.Revision(tag))
		if err != nil {
			tryRemote := fmt.Sprintf("refs/remotes/%s/%s", remoteRef, tag)
			logrus.Debugf("Failed to resolve '%s', trying, '%s'", tag, tryRemote)

			rev, err = r.ResolveRevision(plumbing.Revision(tryRemote))

			if err != nil {
				// TODO: This error never gets surfaced as it's ignored in `getCommit` below..?
				return nil, fmt.Errorf("%w, gone through all fallbacks", ErrGitTagBranchRevisionWrong)
			}
		}

		return r.CommitObject(*rev)
	},
	// TODO: Validate if this is needed
	func(r *git.Repository, tag string) (*object.Commit, error) {
		return r.CommitObject(plumbing.NewHash(tag))
	},
}

func (gs *GitSource) getCommit(r *git.Repository) (*object.Commit, error) {
	// If tag or branch was specified, check out the correct commit
	if gs.tag != "" {
		for _, fn := range getCommitFuncFallback {
			if c, e := fn(r, gs.tag); e == nil && c != nil {
				return c, nil
			}
		}
		return nil, fmt.Errorf("%w, gone through all fallbacks", ErrGitTagBranchRevisionWrong)
	}
	// use default current head
	// Get file content from HEAD commit - as a default commit
	ref, err := r.Head()
	if err != nil {
		return nil, fmt.Errorf("get HEAD: %w", err)
	}
	return r.CommitObject(ref.Hash())
}

// tree grabs hold of a tree at the relevant commit_sha/branch/tag
//
// Abstracted away for future use of directory walking or plain file retrieval
func (gs *GitSource) tree() (*object.Tree, error) {
	logrus.Trace("loader_git.File: gs.getCommit")
	commit, err := gs.getCommit(gs.repo)
	if err != nil {
		return nil, fmt.Errorf("%w\nError: %v", ErrGitOperation, err)
	}

	logrus.Trace("loader_git.File: commit.Tree")
	tree, err := commit.Tree()
	if err != nil {
		return nil, fmt.Errorf("%w\nFailed to get git tree: %v", ErrGitOperation, err)
	}
	return tree, nil
}

type gitSSHAuth struct {
	gitssh.PublicKeys
	config ssh.Config
}

func (a *gitSSHAuth) ClientConfig() (*ssh.ClientConfig, error) {
	cfg, err := a.PublicKeys.ClientConfig()
	if err != nil {
		return nil, err
	}
	cfg.Config = a.config
	return cfg, nil
}

func sshTransportConfig(address string, strict bool) (ssh.Config, error) {
	cfg := ssh.Config{
		KeyExchanges: []string{
			ssh.KeyExchangeMLKEM768X25519, ssh.KeyExchangeCurve25519,
			ssh.KeyExchangeECDHP256, ssh.KeyExchangeECDHP384, ssh.KeyExchangeECDHP521,
			ssh.KeyExchangeDH14SHA256, ssh.KeyExchangeDH16SHA512,
		},
		Ciphers: []string{ssh.CipherAES128GCM, ssh.CipherAES256GCM, ssh.CipherChaCha20Poly1305},
		MACs:    []string{ssh.HMACSHA256ETM, ssh.HMACSHA512ETM},
	}
	match, err := sshLegacyEndpointAllowed(address, sshLegacyCTRVar, strict)
	if err != nil {
		return cfg, err
	}
	if match {
		cfg.Ciphers = append(cfg.Ciphers, ssh.CipherAES128CTR, ssh.CipherAES192CTR, ssh.CipherAES256CTR)
	}
	return cfg, nil
}

func sshLegacyEndpointAllowed(address, variable string, strict bool) (bool, error) {
	raw := os.Getenv(variable)
	if strict || raw == "" {
		return false, nil
	}
	match := false
	for endpoint := range strings.SplitSeq(raw, ",") {
		endpoint = strings.TrimSpace(endpoint)
		host, port, err := net.SplitHostPort(endpoint)
		portNumber, portErr := strconv.ParseUint(port, 10, 16)
		if err != nil || host == "" || strings.ContainsAny(host, "*? \t\r\n") || portErr != nil || portNumber == 0 {
			return false, fmt.Errorf("%w: %s requires comma-separated host:port endpoints without wildcards", ErrGitOperation, variable)
		}
		match = match || strings.EqualFold(address, net.JoinHostPort(host, strconv.FormatUint(portNumber, 10)))
	}
	return match, nil
}

func sshLegacyRSAAllowed(sshConf *SSHConfigAuth, strict bool) (bool, error) {
	port := sshConf.Port
	if port == "" {
		port = "22"
	}
	allowed, err := sshLegacyEndpointAllowed(net.JoinHostPort(sshConf.Hostname, port), sshLegacyRSAVar, strict)
	if err != nil {
		return false, err
	}
	if allowed && strings.EqualFold(sshConf.StrictHostKeyChecking, "no") {
		return false, fmt.Errorf("%w: legacy SSH RSA compatibility requires host-key verification", ErrGitOperation)
	}
	return allowed, nil
}

func sshStrict() (bool, error) {
	value := os.Getenv(sshStrictVar)
	if value == "" {
		return false, nil
	}
	strict, err := strconv.ParseBool(value)
	if err != nil {
		return false, fmt.Errorf("%w: %s must be a boolean", ErrGitOperation, sshStrictVar)
	}
	return strict, nil
}

func (gs *GitSource) getGitSSHAuth(host, port string) (*gitSSHAuth, error) {

	sshDefaultConf := parseDefaultSshConfigFilePaths()
	// values supplied via the GIT_SSH_COMMAND have global precedence
	sshConf := parseGitSshCommandEnv()
	// IF not specified via ENV overrides which have higher priority - fallback to default paths
	if sshConf.ConfigFile == "" {
		sshConf.ConfigFile = sshDefaultConf.ConfigFile
	}

	sshCfgFile := &ssh_config.Config{}
	if sshConf.ConfigFile != "" {
		f, err := os.Open(sshConf.ConfigFile)
		if err != nil {
			return nil, err
		}
		defer f.Close()
		sshCfgFile, err = ssh_config.Decode(f)
		if err != nil {
			return nil, err
		}
	}

	if err := processSSHConfig(sshCfgFile, sshConf, host); err != nil {
		return nil, err
	}
	if port != "" {
		sshConf.Port = port
	}

	if sshConf.IdentityFile == "" {
		sshConf.IdentityFile = sshDefaultConf.IdentityFile
		if sshConf.IdentityFile == "" {
			return nil, fmt.Errorf("%w\nfailed to identify a default identity file for host (%s)", ErrGitOperation, host)
		}
	}

	gs.SshConfig = sshConf
	key, err := os.ReadFile(utils.NormalizeHome(sshConf.IdentityFile))
	if err != nil {
		return nil, fmt.Errorf("%w\nfailed to read identityFile: %v", ErrGitOperation, err)
	}

	strict, err := sshStrict()
	if err != nil {
		return nil, err
	}
	allowLegacyRSA, err := sshLegacyRSAAllowed(sshConf, strict)
	if err != nil {
		return nil, err
	}
	signer, err := sshKeySigner(key, allowLegacyRSA)
	if err != nil {
		return nil, err
	}

	hostKeyCallback, err := hostKeyCallback(sshConf)
	if err != nil {
		return nil, err
	}

	address := net.JoinHostPort(sshConf.Hostname, sshConf.Port)
	cfg, err := sshTransportConfig(address, strict)
	if err != nil {
		return nil, err
	}
	if slices.Contains(cfg.Ciphers, ssh.CipherAES128CTR) {
		if strings.EqualFold(sshConf.StrictHostKeyChecking, "no") {
			return nil, fmt.Errorf("%w: legacy SSH cipher compatibility requires host-key verification", ErrGitOperation)
		}
		logrus.Warnf("SSH AES-CTR compatibility enabled for %s", address)
	}
	if allowLegacyRSA || slices.Contains(cfg.Ciphers, ssh.CipherAES128CTR) {
		expectedAddress := net.JoinHostPort(sshConf.Hostname, sshConf.Port)
		gs.legacyEndpoint = expectedAddress
		verifyHostKey := hostKeyCallback
		hostKeyCallback = func(hostname string, remote net.Addr, key ssh.PublicKey) error {
			if !strings.EqualFold(hostname, expectedAddress) {
				return fmt.Errorf("%w: SSH endpoint %s differs from legacy compatibility endpoint %s", ErrGitOperation, hostname, expectedAddress)
			}
			return verifyHostKey(hostname, remote, key)
		}
	}
	return &gitSSHAuth{
		config: cfg,
		PublicKeys: gitssh.PublicKeys{
			User:   sshConf.User,
			Signer: signer,
			HostKeyCallbackHelper: gitssh.HostKeyCallbackHelper{
				HostKeyCallback: hostKeyCallback,
				HostKeyAlgorithms: []string{
					ssh.CertAlgoED25519v01, ssh.CertAlgoECDSA256v01, ssh.CertAlgoECDSA384v01, ssh.CertAlgoECDSA521v01,
					ssh.CertAlgoRSASHA512v01, ssh.CertAlgoRSASHA256v01,
					ssh.KeyAlgoED25519, ssh.KeyAlgoECDSA256, ssh.KeyAlgoECDSA384, ssh.KeyAlgoECDSA521,
					ssh.KeyAlgoRSASHA512, ssh.KeyAlgoRSASHA256,
				},
			},
		},
	}, nil
}

// hostKeyCallback verifies SSH server identity using configured OpenSSH known-host files.
// StrictHostKeyChecking=no is the sole host-verification opt-out and is deliberately noisy.
func hostKeyCallback(sshConf *SSHConfigAuth) (ssh.HostKeyCallback, error) {
	strict, err := sshStrict()
	if err != nil {
		return nil, err
	}
	allowLegacyRSA, err := sshLegacyRSAAllowed(sshConf, strict)
	if err != nil {
		return nil, err
	}
	if strings.EqualFold(sshConf.StrictHostKeyChecking, "no") {
		if strict {
			return nil, fmt.Errorf("%w: %s forbids StrictHostKeyChecking=no", ErrGitOperation, sshStrictVar)
		}
		logrus.Warn("SSH host-key verification is disabled by StrictHostKeyChecking=no")
		return func(_ string, _ net.Addr, key ssh.PublicKey) error { return checkSSHKey(key, false) }, nil
	}

	if err := validateConfiguredKnownHostsFiles(sshConf); err != nil {
		return nil, err
	}
	paths := knownHostsFiles(sshConf)
	if len(paths) == 0 {
		return nil, fmt.Errorf("%w\nno readable known-hosts file is available for %s; configure UserKnownHostsFile or add the host key", ErrGitOperation, sshConf.Hostname)
	}
	callback, err := knownhosts.New(paths...)
	if err != nil {
		return nil, fmt.Errorf("%w\nfailed to load known-hosts files for %s: %v", ErrGitOperation, sshConf.Hostname, err)
	}
	effectivePort := sshConf.Port
	if effectivePort == "" {
		effectivePort = "22"
	}
	effectiveAddress := net.JoinHostPort(sshConf.Hostname, effectivePort)
	if allowLegacyRSA {
		logrus.Warnf("SSH RSA keys below 2048 bits are permitted for %s by %s; rotate undersized keys", effectiveAddress, sshLegacyRSAVar)
	}
	return func(hostname string, remote net.Addr, key ssh.PublicKey) error {
		if err := checkSSHKey(key, allowLegacyRSA); err != nil {
			return fmt.Errorf("SSH host key for %s: %w", effectiveAddress, err)
		}
		if err := callback(hostname, remote, key); err != nil {
			return fmt.Errorf("%w: SSH host-key verification failed for %s; verify the effective host and port in the configured known-hosts file", err, effectiveAddress)
		}
		return nil
	}, nil
}

func validateConfiguredKnownHostsFiles(sshConf *SSHConfigAuth) error {
	for _, configured := range []struct {
		label string
		paths []string
	}{
		{"UserKnownHostsFile", configuredKnownHosts(sshConf.UserKnownHostsFiles, sshConf.UserKnownHostsFile)},
		{"GlobalKnownHostsFile", configuredKnownHosts(sshConf.SystemKnownHostsFiles, sshConf.SystemKnownHostsFile)},
	} {
		for _, candidate := range configured.paths {
			path := filepath.Clean(utils.NormalizeHome(candidate))
			info, err := os.Stat(path)
			if err != nil || info.IsDir() {
				return fmt.Errorf("%w\nconfigured %s is not a readable known-hosts file: %s", ErrGitOperation, configured.label, path)
			}
		}
	}
	return nil
}

func configuredKnownHosts(paths []string, legacy string) []string {
	if len(paths) > 0 {
		return paths
	}
	if legacy == "" {
		return nil
	}
	fields, ok := splitSSHConfigPaths(legacy)
	if !ok {
		return []string{legacy}
	}
	return fields
}

var platformDefaultKnownHostsFiles = defaultPlatformKnownHostsFiles

func defaultPlatformKnownHostsFiles() []string {
	if runtime.GOOS == "windows" {
		programData := os.Getenv("ProgramData")
		if programData == "" {
			programData = `C:\\ProgramData`
		}
		return []string{filepath.Join(programData, "ssh", "ssh_known_hosts")}
	}
	return []string{"/etc/ssh/ssh_known_hosts", "/etc/ssh/ssh_known_hosts2"}
}

func knownHostsFiles(sshConf *SSHConfigAuth) []string {
	var candidates []string
	if configured := configuredKnownHosts(sshConf.UserKnownHostsFiles, sshConf.UserKnownHostsFile); len(configured) > 0 {
		candidates = append(candidates, configured...)
	} else {
		homeDir := utils.MustGetUserHomeDir()
		candidates = append(candidates,
			filepath.Join(homeDir, ".ssh", "known_hosts"),
			filepath.Join(homeDir, ".ssh", "known_hosts2"),
		)
	}
	if configured := configuredKnownHosts(sshConf.SystemKnownHostsFiles, sshConf.SystemKnownHostsFile); len(configured) > 0 {
		candidates = append(candidates, configured...)
	} else {
		candidates = append(candidates, platformDefaultKnownHostsFiles()...)
	}

	files := make([]string, 0, len(candidates))
	for _, candidate := range candidates {
		candidate = filepath.Clean(utils.NormalizeHome(candidate))
		if info, err := os.Stat(candidate); err == nil && !info.IsDir() {
			files = append(files, candidate)
		}
	}
	return files
}

// parseGitSshCommandEnv looks for the conventional GIT_SSH_COMMAND variable
// if set it will use the values for identity and/or config file
func parseGitSshCommandEnv() *SSHConfigAuth {
	sshConf := &SSHConfigAuth{}
	gsc := os.Getenv(GitSshCommandVar)
	args, err := shell.Fields(preserveSSHPathBackslashes(gsc), nil)
	if err != nil {
		logrus.Debugf("unable to parse %s: %v", GitSshCommandVar, err)
		return sshConf
	}
	if len(args) < 1 {
		return sshConf
	}
	// use posix flag package for these flags
	pflagSet := pflag.NewFlagSet("gitsshcommand", pflag.ContinueOnError)
	identity := pflagSet.StringP("identity", "i", "", "identity file - i.e. the private key to use")
	confFile := pflagSet.StringP("file", "F", "", "config file override")
	optionParam := pflagSet.StringToStringP("", "o", nil, "options parameter")

	_ = pflagSet.Parse(args)

	sshConf.IdentityFile = *identity
	sshConf.ConfigFile = *confFile

	for key, v := range *optionParam {
		// Keep this as switch in case we want to introduce additional parameters from the `-oParam=Val` option set in SSH.
		switch strings.ToLower(key) {
		case "hostname":
			sshConf.Hostname = v
		case "port":
			sshConf.Port = v
		case "userknownhostsfile":
			sshConf.UserKnownHostsFile = v
			sshConf.UserKnownHostsFiles = append(sshConf.UserKnownHostsFiles, v)
		case "globalknownhostsfile", "systemknownhostsfile":
			sshConf.SystemKnownHostsFile = v
			sshConf.SystemKnownHostsFiles = append(sshConf.SystemKnownHostsFiles, v)
		case "stricthostkeychecking":
			sshConf.StrictHostKeyChecking = v
		default:
			logrus.Debugf("option: %s, currently not supported with GIT_SSH_COMMAND", key)
		}
	}
	// pflag's StringToString map retains only the last repeated -o option. Keep
	// all known-host directives in command order for OpenSSH-compatible trust
	// file precedence.
	sshConf.UserKnownHostsFiles = sshOptionValues(args, "userknownhostsfile")
	if len(sshConf.UserKnownHostsFiles) > 0 {
		sshConf.UserKnownHostsFile = sshConf.UserKnownHostsFiles[0]
	}
	sshConf.SystemKnownHostsFiles = sshOptionValues(args, "globalknownhostsfile", "systemknownhostsfile")
	if len(sshConf.SystemKnownHostsFiles) > 0 {
		sshConf.SystemKnownHostsFile = sshConf.SystemKnownHostsFiles[0]
	}

	return sshConf
}

func sshOptionValues(args []string, options ...string) []string {
	var values []string
	for index := 0; index < len(args); index++ {
		argument := args[index]
		if argument == "-o" {
			index++
			if index >= len(args) {
				break
			}
			argument = args[index]
		} else if strings.HasPrefix(argument, "-o") {
			argument = strings.TrimPrefix(argument, "-o")
		} else {
			continue
		}
		key, value, found := strings.Cut(argument, "=")
		if found && matchesSSHOption(key, options) {
			values = append(values, value)
		}
	}
	return values
}

func matchesSSHOption(key string, options []string) bool {
	for _, option := range options {
		if strings.EqualFold(key, option) {
			return true
		}
	}
	return false
}

// parseDefaultSshConfigFilePaths parses GIT_SSH_COMMAND and sets the default paths for:
//
//	configFile
//	identityFile
//
// if none were provided
func parseDefaultSshConfigFilePaths() *SSHConfigAuth {
	defaultFilePaths := &SSHConfigAuth{}
	homeDir := filepath.Join(utils.MustGetUserHomeDir())
	// try default location if not specified via GIT_SSH_COMMAND
	if defaultFilePaths.ConfigFile == "" {
		for _, cf := range []string{
			filepath.Join(homeDir, ".ssh", "config"),
			filepath.Join("/", "etc", "ssh", "ssh_config"),
		} {
			if utils.FileExists(cf) {
				defaultFilePaths.ConfigFile = cf
				break
			}
		}
	}
	// try default location if not specified via GIT_SSH_COMMAND
	if defaultFilePaths.IdentityFile == "" {
		for _, idf := range []string{
			filepath.Join(homeDir, ".ssh", "id_rsa"),
			filepath.Join(homeDir, ".ssh", "id_ed25519"),
		} {
			if utils.FileExists(idf) {
				defaultFilePaths.IdentityFile = idf
				break
			}
		}
	}
	return defaultFilePaths
}

// processSSHConfig extracts the relevant info from a config file, merging with
// values supplied through GIT_SSH_COMMAND, which take precedence.
func processSSHConfig(fileSSHCfg *ssh_config.Config, sshConfig *SSHConfigAuth, hostname string) error {
	mergeSSHScalarDefaults(fileSSHCfg, sshConfig, hostname)
	mergeSSHIdentityFile(fileSSHCfg, sshConfig, hostname)
	if err := mergeSSHKnownHostsFiles(fileSSHCfg, sshConfig, hostname); err != nil {
		return err
	}
	mergeSSHStrictHostKeyChecking(fileSSHCfg, sshConfig, hostname)
	return nil
}

func mergeSSHScalarDefaults(fileSSHCfg *ssh_config.Config, sshConfig *SSHConfigAuth, hostname string) {
	setSSHConfigValue(fileSSHCfg, hostname, "Port", "22", &sshConfig.Port)
	setSSHConfigValue(fileSSHCfg, hostname, "User", "git", &sshConfig.User)
	setSSHConfigValue(fileSSHCfg, hostname, "Hostname", hostname, &sshConfig.Hostname)
}

func setSSHConfigValue(fileSSHCfg *ssh_config.Config, hostname, option, defaultValue string, value *string) {
	if *value != "" {
		return
	}
	*value, _ = fileSSHCfg.Get(hostname, option)
	if *value == "" {
		*value = defaultValue
	}
}

func mergeSSHIdentityFile(fileSSHCfg *ssh_config.Config, sshConfig *SSHConfigAuth, hostname string) {
	if sshConfig.IdentityFile == "" {
		sshConfig.IdentityFile, _ = fileSSHCfg.Get(hostname, "IdentityFile")
	}
}

func mergeSSHKnownHostsFiles(fileSSHCfg *ssh_config.Config, sshConfig *SSHConfigAuth, hostname string) error {
	if err := mergeSSHKnownHostsFile(fileSSHCfg, hostname, "UserKnownHostsFile", &sshConfig.UserKnownHostsFiles, &sshConfig.UserKnownHostsFile); err != nil {
		return err
	}
	return mergeSSHKnownHostsFile(fileSSHCfg, hostname, "GlobalKnownHostsFile", &sshConfig.SystemKnownHostsFiles, &sshConfig.SystemKnownHostsFile)
}

func mergeSSHKnownHostsFile(fileSSHCfg *ssh_config.Config, hostname, option string, paths *[]string, legacyPath *string) error {
	if len(*paths) > 0 || *legacyPath != "" {
		return nil
	}
	var err error
	*paths, err = sshConfigPathValues(fileSSHCfg, hostname, option)
	if err != nil {
		return err
	}
	if len(*paths) > 0 {
		*legacyPath = (*paths)[0]
	}
	return nil
}

func sshConfigPathValues(fileSSHCfg *ssh_config.Config, hostname, option string) ([]string, error) {
	var paths []string
	for _, host := range fileSSHCfg.Hosts {
		hostPaths, err := sshConfigHostPathValues(host, hostname, option)
		if err != nil {
			return nil, err
		}
		paths = append(paths, hostPaths...)
	}
	return paths, nil
}

func sshConfigHostPathValues(host *ssh_config.Host, hostname, option string) ([]string, error) {
	if !host.Matches(hostname) {
		return nil, nil
	}
	var paths []string
	for _, node := range host.Nodes {
		nodePaths, err := sshConfigNodePathValues(node, hostname, option)
		if err != nil {
			return nil, err
		}
		paths = append(paths, nodePaths...)
	}
	return paths, nil
}

func sshConfigNodePathValues(node ssh_config.Node, hostname, option string) ([]string, error) {
	switch value := node.(type) {
	case *ssh_config.KV:
		if strings.EqualFold(value.Key, option) {
			return splitSSHConfigPathDirective(value), nil
		}
	case *ssh_config.Include:
		return includedSSHConfigPathValues(value, hostname, option)
	}
	return nil, nil
}

func includedSSHConfigPathValues(include *ssh_config.Include, hostname, option string) ([]string, error) {
	included, _ := include.GetAll(hostname, option)
	var paths []string
	for _, value := range included {
		includedPaths, err := splitIncludedSSHConfigPaths(value)
		if err != nil {
			return nil, err
		}
		paths = append(paths, includedPaths...)
	}
	return paths, nil
}

func splitIncludedSSHConfigPaths(value string) ([]string, error) {
	if strings.Contains(value, `"`) || hasEscapedSSHPathSeparator(value) {
		paths, ok := splitSSHConfigPaths(restoreStrippedSSHConfigQuotes(value))
		if ok {
			return paths, nil
		}
	}

	fields := strings.Fields(value)
	if len(fields) < 2 {
		return []string{value}, nil
	}
	literalExists := sshConfigPathExists(value)
	fieldsExist := allSSHConfigPathsExist(fields)
	if literalExists && fieldsExist {
		return nil, fmt.Errorf("%w\nambiguous known-host path boundaries in included SSH configuration", ErrGitOperation)
	}
	if fieldsExist {
		return fields, nil
	}
	return []string{value}, nil
}

func restoreStrippedSSHConfigQuotes(value string) string {
	firstQuote := strings.IndexByte(value, '"')
	lastQuote := strings.LastIndexByte(value, '"')
	if firstQuote > 0 && lastQuote > firstQuote && lastQuote+1 < len(value) && !isSSHConfigWhitespace(value[firstQuote-1]) && !isSSHConfigWhitespace(value[lastQuote+1]) {
		return `"` + value + `"`
	}
	return value
}

func isSSHConfigWhitespace(character byte) bool {
	return character == ' ' || character == '\t' || character == '\r' || character == '\n'
}

func allSSHConfigPathsExist(paths []string) bool {
	for _, path := range paths {
		if !sshConfigPathExists(path) {
			return false
		}
	}
	return true
}

func sshConfigPathExists(path string) bool {
	info, err := os.Stat(filepath.Clean(utils.NormalizeHome(path)))
	return err == nil && !info.IsDir()
}

func splitSSHConfigPathDirective(value *ssh_config.KV) []string {
	line := strings.TrimSpace(value.String())
	if len(line) < len(value.Key) {
		return []string{value.Value}
	}
	line = strings.TrimSpace(line[len(value.Key):])
	line = strings.TrimSpace(strings.TrimPrefix(line, "="))
	paths, ok := splitSSHConfigPaths(line)
	if !ok || len(paths) == 0 {
		return []string{value.Value}
	}
	return paths
}

func hasEscapedSSHPathSeparator(value string) bool {
	for index, character := range value {
		if character == '\\' && index+1 < len(value) && isSSHPathEscape(rune(value[index+1])) {
			return true
		}
	}
	return false
}

func splitSSHConfigPaths(value string) ([]string, bool) {
	paths, err := shell.Fields(escapeSSHPathVariables(preserveSSHPathBackslashes(value)), nil)
	return paths, err == nil
}

func escapeSSHPathVariables(value string) string {
	var escaped strings.Builder
	for index, character := range value {
		if character == '$' && (index == 0 || value[index-1] != '\\') {
			escaped.WriteRune('\\')
		}
		escaped.WriteRune(character)
	}
	return escaped.String()
}

func preserveSSHPathBackslashes(value string) string {
	characters := []rune(value)
	var preserved strings.Builder
	for index, character := range characters {
		if character == '\\' && index+1 < len(characters) && !isSSHPathEscape(characters[index+1]) {
			preserved.WriteRune('\\')
		}
		preserved.WriteRune(character)
	}
	return preserved.String()
}

func isSSHPathEscape(character rune) bool {
	return character == ' ' || character == '\t' || character == '\'' || character == '"' || character == '#'
}

func mergeSSHStrictHostKeyChecking(fileSSHCfg *ssh_config.Config, sshConfig *SSHConfigAuth, hostname string) {
	if sshConfig.StrictHostKeyChecking == "" {
		sshConfig.StrictHostKeyChecking, _ = fileSSHCfg.Get(hostname, "StrictHostKeyChecking")
	}
}
