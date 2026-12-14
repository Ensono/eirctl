package config_test

import (
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Ensono/eirctl/internal/config"
	"github.com/Ensono/eirctl/internal/schema"
	"github.com/Ensono/eirctl/internal/securehttp"
	"github.com/Ensono/eirctl/internal/utils"
	"github.com/Ensono/eirctl/runner"
	"github.com/Ensono/eirctl/task"
	"github.com/Ensono/eirctl/variables"
	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/object"
)

var sampleCfg = []byte(`{"tasks": {"task1": {"command": ["true"]}}}`)

func isolateConfigTestHome(t *testing.T) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
}

func importTLSServer(t *testing.T, handler http.Handler) *httptest.Server {
	t.Helper()
	server := httptest.NewTLSServer(handler)
	t.Cleanup(server.Close)
	pool := x509.NewCertPool()
	pool.AddCert(server.Certificate())
	previous := http.DefaultTransport
	http.DefaultTransport = &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool}}
	t.Cleanup(func() { http.DefaultTransport = previous })
	return server
}

// createFilesystemTestRepo creates a real, filesystem-backed Git repo in a tmp dir.
func createFilesystemTestRepo(t *testing.T, files map[string]string, branch string) (repo *git.Repository, dir string) {
	t.Helper()

	// Create temp directory for the git init repo
	dir, err := os.MkdirTemp("", "testrepo")
	if err != nil {
		t.Fatalf("failed to create temp dir: %v", err)
	}

	repo, err = git.PlainInit(dir, false)
	if err != nil {
		os.RemoveAll(dir)
		t.Fatalf("failed to init repo: %v", err)
	}

	wt, err := repo.Worktree()
	if err != nil {
		os.RemoveAll(dir)
		t.Fatalf("failed to get worktree: %v", err)
	}

	for path, content := range files {
		fullPath := filepath.Join(dir, path)
		if err := os.MkdirAll(filepath.Dir(fullPath), 0755); err != nil {
			t.Fatalf("failed to create file dirs: %v", err)
		}
		if err := os.WriteFile(fullPath, []byte(content), 0644); err != nil {
			t.Fatalf("failed to write file: %v", err)
		}
		if _, err := wt.Add(path); err != nil {
			t.Fatalf("failed to add file to index: %v", err)
		}
	}

	commitHash, err := wt.Commit("initial commit", &git.CommitOptions{
		Author: &object.Signature{
			Name:  "tester",
			Email: "tester@example.com",
			When:  time.Now(),
		},
	})
	if err != nil {
		t.Fatalf("failed to commit: %v", err)
	}

	if branch != "" && branch != "master" {
		ref := plumbing.NewHashReference(plumbing.NewBranchReferenceName(branch), commitHash)
		if err := repo.Storer.SetReference(ref); err != nil {
			t.Fatalf("failed to set branch ref: %v", err)
		}
	}

	return repo, dir
}

func TestLoader_Load_Git(t *testing.T) {
	t.Setenv("EIRCTL_ALLOW_LEGACY_GIT", "")
	isolateConfigTestHome(t)
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}

	_, dir := createFilesystemTestRepo(t, map[string]string{"eirctl.yaml": `
contexts:
  local_wth_quote:
    quote: "'"
tasks:
  task:git:
    command:
      - echo "from git"
`}, "")

	testYaml := fmt.Sprintf(`import:
  - git::file://%s//%s

tasks:
  task1:
    command:
      - echo true
`, dir, "eirctl.yaml")

	f, err := os.CreateTemp("", "test-yaml-*.yaml")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.Write([]byte(testYaml))
	defer os.RemoveAll(dir)
	defer os.RemoveAll(f.Name())

	cl := config.NewConfigLoader(config.NewConfig())
	cfg, err := cl.Load(f.Name())
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Tasks["task1"] == nil || cfg.Tasks["task1"].Commands[0] != "echo true" {
		t.Error("yaml parsing failed")
	}

	if cfg.Contexts["local_wth_quote"].Quote != `'` {
		t.Error("context's quote parsing failed")
	}

	cl = config.NewConfigLoader(config.NewConfig())
	cl.WithDir(filepath.Join(cwd, "testdata", "nested"))
	cfg, err = cl.Load("")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := cfg.Tasks["test-task"]; !ok {
		t.Error("yaml parsing failed")
	}

	_, err = cl.LoadGlobalConfig()
	if err != nil {
		t.Fatal()
	}
}

func TestLoader_Load(t *testing.T) {
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}

	cl := config.NewConfigLoader(config.NewConfig())
	cfg, err := cl.Load(filepath.Join(cwd, "testdata", "test.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Tasks["task1"] == nil || cfg.Tasks["task1"].Commands[0] != "echo true" {
		t.Error("yaml parsing failed")
	}

	if cfg.Contexts["local_wth_quote"].Quote != `'` {
		t.Error("context's quote parsing failed")
	}

	cl = config.NewConfigLoader(config.NewConfig())
	cl.WithDir(filepath.Join(cwd, "testdata", "nested"))
	cfg, err = cl.Load("")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := cfg.Tasks["test-task"]; !ok {
		t.Error("yaml parsing failed")
	}

	_, err = cl.LoadGlobalConfig()
	if err != nil {
		t.Fatal()
	}
}

func TestLoader_Load_task_check(t *testing.T) {
	t.TempDir()
	f, err := os.CreateTemp(t.TempDir(), "task-tester-*")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write([]byte(`tasks:
  task:check:default:vars:
    command: "echo -n 'os: {{ .Current.OS }} arch: {{ .Current.Arch }}'"`)); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}

	cl := config.NewConfigLoader(config.NewConfig())
	cfg, err := cl.Load(f.Name())
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Tasks["task:check:default:vars"] == nil || cfg.Tasks["task:check:default:vars"].Commands[0] != "echo -n 'os: {{ .Current.OS }} arch: {{ .Current.Arch }}'" {
		t.Error("yaml parsing failed")
	}
}

func Test_LoadImport(t *testing.T) {
	isolateConfigTestHome(t)

	tmpFile, err := os.CreateTemp("", "imprt-tes*")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(tmpFile.Name())
	testSrv := importTLSServer(t, http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		writer.Header().Set("Content-Type", "application/x-yaml")
		_, err := fmt.Fprintf(writer, `
import:
  - %s
  - %s
tasks:
  task1:
    command:
      - true
`, tmpFile.Name(), tmpFile.Name())
		if err != nil {
			t.Errorf("failed to write bytes to response stream")
		}
	}))
	loaderTYaml := fmt.Sprintf(`import:
  - %s
  - %s
  - %s
tasks:
  task2:
    command: echo true`, testSrv.URL, tmpFile.Name(), testSrv.URL)
	if _, err := tmpFile.Write([]byte(loaderTYaml)); err != nil {
		t.Fatal(err)
	}

	cl := config.NewConfigLoader(config.NewConfig())
	cfg, err := cl.Load(tmpFile.Name())
	if err != nil {
		t.Fatal(err)
	}

	if cfg == nil {
		t.Fatal("got nil cfg")
	}

	if len(cfg.Tasks) != 2 {
		t.Fatalf("got %v, wanted 2", len(cfg.Tasks))
	}
}
func TestLoader_resolveDefaultConfigFile(t *testing.T) {
	cl := config.NewConfigLoader(config.NewConfig())
	cl.WithDir(filepath.Join(cl.Dir(), "testdata"))

	file, err := cl.ResolveDefaultConfigFile()
	if err != nil {
		t.Fatal(err)
	}

	if filepath.Base(file) != "tasks.yaml" {
		t.Error()
	}

	cl.WithDir("/")
	file, err = cl.ResolveDefaultConfigFile()
	if err == nil || file != "" {
		t.Error()
	}
}

func TestLoader_LoadDirImport(t *testing.T) {
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}

	cl := config.NewConfigLoader(config.NewConfig())
	conf, err := cl.Load(filepath.Join(cwd, "testdata", "dir-dep-import.yaml"))
	if err != nil {
		t.Fatal(err)
	}

	if len(conf.Tasks) != 6 {
		t.Error()
	}
}

// TODO: tests for StringSlice in Unmarshall & Clash key

func TestLoader_ReadConfigFromURL(t *testing.T) {
	isolateConfigTestHome(t)
	// yaml needs to be run separately "¯\_(ツ)_/¯"
	t.Run("yaml parsed correctly", func(t *testing.T) {
		srv := importTLSServer(t, http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
			writer.Header().Set("Content-Type", "application/x-yaml")
			_, err := writer.Write([]byte(`
tasks:
  task1:
    command:
      - true
`))
			if err != nil {
				t.Errorf("failed to write bytes to response stream")
			}
		}))
		cl := config.NewConfigLoader(config.NewConfig())
		m, err := cl.Load(srv.URL)
		if err != nil {
			t.Fatalf("got error, wanted nil: %v", err)
		}
		if len(m.Tasks) != 1 {
			t.Errorf("got %v count, wanted %v task count", len(m.Tasks), 1)
		}
	})
}

func TestLoader_errors(t *testing.T) {
	isolateConfigTestHome(t)
	t.Run("on failed status code", func(t *testing.T) {
		srv := importTLSServer(t, http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
			writer.WriteHeader(500)
		}))
		cl := config.NewConfigLoader(config.NewConfig())
		_, err := cl.Load(srv.URL)
		if err == nil {
			t.Fatal("got nil, wanted error")
		}
	})
}

func TestLoader_LoadGlobalConfig(t *testing.T) {
	h := os.TempDir()
	originalHomeNix, originalHomeWin := os.Getenv("HOME"), os.Getenv("USERPROFILE")
	os.Setenv("HOME", h)
	// windows...
	os.Setenv("USERPROFILE", h)

	defer func() {
		_ = os.RemoveAll(filepath.Join(h, ".eirctl"))
		os.Setenv("HOME", originalHomeNix)
		// windows...
		os.Setenv("USERPROFILE", originalHomeWin)
	}()

	err := os.Mkdir(filepath.Join(h, ".eirctl"), 0744)
	if err != nil {
		t.Fatal(err)
	}

	err = os.WriteFile(filepath.Join(h, ".eirctl", "config.yaml"), []byte(sampleCfg), 0644)
	if err != nil {
		t.Fatal(err)
	}

	cl := config.NewConfigLoader(config.NewConfig())
	// cl.homeDir = h
	cfg, err := cl.LoadGlobalConfig()
	if err != nil {
		t.Fatal()
	}

	if len(cfg.Tasks) == 0 {
		t.Error()
	}
}

func TestLoader_contexts(t *testing.T) {
	dir, _ := os.MkdirTemp(os.TempDir(), "context*")
	fname := filepath.Join(dir, "context.yaml")

	f, _ := os.Create(fname)
	defer os.RemoveAll(dir)
	f.Write([]byte(`contexts:
  docker:context:
    executable:
      bin: docker
      args:
        - "run"
        - "--rm"
        - "alpine"
        - "sh"
        - "-c"
    quote: "'"
    envfile:
      generate: true
      exclude:
        - PATH
  powershell:
    container:
      name: ensono/eir-infrastructure:1.1.251
      shell: pwsh
      shell_args:
        - -NonInteractive
        - -Command
      container_args: []
    envfile:
      exclude:
        - SOURCEVERSIONMESSAGE
        - JAVA
        - GO
        - HOMEBREW
  dind:
    container:
      name: ensono/eir-infrastructure:1.1.251
      enable_dind: true
      entrypoint: ["/usr/bin/env"]
      shell: bash
      shell_args:
        - -c
      container_args: []
    envfile:
      exclude:
        - SOURCEVERSIONMESSAGE
        - JAVA
        - GO
        - HOMEBREW
`))
	_ = os.Unsetenv("DOCKER_HOST")

	loader := config.NewConfigLoader(config.NewConfig())
	loader.WithStrictDecoder()
	def, err := loader.Load(fname)
	if err != nil {
		t.Fatal(err)
	}
	if len(def.Contexts) != 3 {
		t.Errorf("got: %v\nwanted: 3\n", len(def.Contexts))
	}
	pwshContainer, ok := def.Contexts["powershell"]
	if !ok {
		t.Errorf("powershell context not found")
	}
	dindContainer, ok := def.Contexts["dind"]
	if !ok {
		t.Errorf("dind context not found")
	}

	oldDockerContext, ok := def.Contexts["docker:context"]
	if !ok {
		t.Errorf("powershell context not found")
	}

	if pwshContainer.Container() == nil {
		t.Errorf("\npwshContainer IsContainer not correctly processed\n\ngot: %v\nwanted: false", pwshContainer.Container())
	}

	if dindContainer.Container() == nil {
		t.Errorf("\ndindContainer IsContainer not correctly processed\n\ngot: %v\nwanted: false", dindContainer.Container())
	}

	if oldDockerContext.Executable == nil {
		t.Errorf("\noldDockerContext IsContainer not correctly processed\n\ngot: %v\nwanted: false", oldDockerContext.Executable)
	}

	if len(dindContainer.Container().Volumes()) != 2 {
		t.Errorf("dindContainer incorrectly parsed args: %v", 2)
	}
}

func TestLoader_contexts_with_containerArgs(t *testing.T) {
	ttests := map[string]struct {
		contexts        []byte
		expectVolsCount int
	}{
		"includes forbidden args": {
			contexts: []byte(`contexts:
  test:args:
    container:
      name: ensono/eir-infrastructure:1.1.251
      shell: pwsh
      shell_args:
        - -NonInteractive
        - -Command
      container_args: ["--user foo","-v /var/run/docker.sock:/var/run/docker.sock"]
    envfile:
      exclude:
        - SOURCEVERSIONMESSAGE
        - JAVA
        - GO
        - HOMEBREW`),
			expectVolsCount: 1,
		},
		"includes NO forbidden args": {
			contexts: []byte(`contexts:
  test:args:
    container:
      name: ensono/eir-infrastructure:1.1.251
      shell: pwsh
      shell_args:
        - -NonInteractive
        - -Command
      container_args: ["--user foo","-v /foo:/foo"]
      enable_dind: true
    envfile:
      exclude:
        - SOURCEVERSIONMESSAGE
        - JAVA
        - GO
        - HOMEBREW`),
			expectVolsCount: 3,
		},
		"includes ONLY forbidden args": {
			contexts: []byte(`contexts:
  test:args:
    container:
      name: ensono/eir-infrastructure:1.1.251
      shell: pwsh
      shell_args:
        - -NonInteractive
        - -Command
      container_args: ["--privileged","-v /var/run/docker.sock:/var/run/docker.sock"]
    envfile:
      exclude:
        - SOURCEVERSIONMESSAGE
        - JAVA
        - GO
        - HOMEBREW`),
			expectVolsCount: 1,
		},
	}
	for name, tt := range ttests {
		t.Run(name, func(t *testing.T) {
			dir, _ := os.MkdirTemp(os.TempDir(), "context*")
			fname := filepath.Join(dir, "context.yaml")

			f, _ := os.Create(fname)
			defer os.RemoveAll(dir)
			f.Write(tt.contexts)
			loader := config.NewConfigLoader(config.NewConfig())
			loader.WithStrictDecoder()
			def, err := loader.Load(fname)
			if err != nil {
				t.Fatal(err)
			}

			testArgsContainer, ok := def.Contexts["test:args"]
			if !ok {
				t.Errorf("test:args context not found")
			}

			if testArgsContainer.Container() == nil {
				t.Errorf("\ntest:args IsContainer not correctly processed\n\ngot: %v\nwanted: Container", testArgsContainer.Container())
			}
			gotVols := testArgsContainer.Container().Volumes()
			if len(gotVols) != tt.expectVolsCount {
				t.Errorf("dindContainer set volumes count to %v, wanted: %v\n", len(gotVols), tt.expectVolsCount)
			}
			if !slices.Equal(testArgsContainer.Container().ShellArgs, []string{"pwsh", "-NonInteractive", "-Command"}) {
				t.Errorf("dindContainer incorrectly parsed shellArgs: %v, wanted: %v\n", testArgsContainer.Container().ShellArgs, []string{"pwsh", "-NonInteractive", "-Command"})
			}
		})
	}
}

func TestLoader_contexts_with_containerArgs_errors(t *testing.T) {
	ttests := map[string]struct {
		contexts []byte
	}{
		"includes user args duplicates": {
			contexts: []byte(`contexts:
  test:args:
    container:
      name: ensono/eir-infrastructure:1.1.251
      shell: pwsh
      shell_args:
        - -NonInteractive
        - -Command
      container_args: ["--user foo","-u foo", "-v /var/run/docker.sock:/var/run/docker.sock"]
    envfile:
      exclude:
        - SOURCEVERSIONMESSAGE
        - JAVA
        - GO
        - HOMEBREW`),
		},
	}
	for name, tt := range ttests {
		t.Run(name, func(t *testing.T) {
			dir, _ := os.MkdirTemp(os.TempDir(), "context*")
			fname := filepath.Join(dir, "context.yaml")

			f, _ := os.Create(fname)
			defer os.RemoveAll(dir)
			f.Write(tt.contexts)
			loader := config.NewConfigLoader(config.NewConfig())
			loader.WithStrictDecoder()
			_, err := loader.Load(fname)
			if err == nil {
				t.Fatal(err)
			}
		})
	}
}

func Test_Loader_Validate(t *testing.T) {
	t.Run("correctly references config", func(t *testing.T) {
		mcfg := &config.Config{
			Tasks: map[string]*task.Task{
				"foo":         {Context: "exists"},
				"no_ctx_task": {Name: "no_ctx_task", Context: ""},
			},
			Contexts: map[string]*runner.ExecutionContext{
				"exists": runner.NewExecutionContext(nil, "", variables.NewVariables(), nil, nil, nil, nil, nil),
			},
		}
		cfg := config.NewConfigLoader(mcfg)
		if _, err := cfg.Validate(); err != nil {
			t.Errorf("got %v, wanted nil", err)
		}
	})

	t.Run("errors on missing context reference", func(t *testing.T) {
		mcfg := &config.Config{
			Tasks: map[string]*task.Task{
				"foo": {Name: "foo", Context: "not_found"},
			},
			Contexts: map[string]*runner.ExecutionContext{
				"exists": runner.NewExecutionContext(nil, "", variables.NewVariables(), nil, nil, nil, nil, nil),
			},
		}
		cfg := config.NewConfigLoader(mcfg)
		_, err := cfg.Validate()
		if err == nil {
			t.Errorf("got nil, wanted %v", config.ErrValidation)
		}
		if !errors.Is(err, config.ErrValidation) {
			t.Errorf("incorrect error type thrown, got %q, wanted %q", err, config.ErrValidation)
		}
	})
}

func Test_ImportFiles_LocalFile(t *testing.T) {
	// Create a temp directory for the project
	projectDir, err := os.MkdirTemp("", "import-files-test-*")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(projectDir)

	// Create a script file to import
	scriptContent := "#!/bin/bash\necho deployed\n"
	scriptFile := filepath.Join(projectDir, "source-deploy.sh")
	if err := os.WriteFile(scriptFile, []byte(scriptContent), 0755); err != nil {
		t.Fatal(err)
	}

	// Create eirctl config with import referencing the local file
	configContent := fmt.Sprintf(`
import:
  - src: %s
    dest: target-deploy.sh

tasks:
  task1:
    command:
      - echo hello
`, scriptFile)

	configFile := filepath.Join(projectDir, "eirctl.yaml")
	if err := os.WriteFile(configFile, []byte(configContent), 0644); err != nil {
		t.Fatal(err)
	}

	cl := config.NewConfigLoader(config.NewConfig())
	cl.WithDir(projectDir)
	_, err = cl.Load(configFile)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// Verify the file was written to project root (explicit dest)
	destPath := filepath.Join(projectDir, "target-deploy.sh")
	content, err := os.ReadFile(destPath)
	if err != nil {
		t.Fatalf("expected file at %s, got error: %v", destPath, err)
	}
	if string(content) != scriptContent {
		t.Errorf("got %q, wanted %q", string(content), scriptContent)
	}
}

func Test_ImportFiles_NestedDest(t *testing.T) {
	projectDir, err := os.MkdirTemp("", "import-files-nested-*")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(projectDir)

	scriptContent := "#!/bin/bash\necho terraform init\n"
	scriptFile := filepath.Join(projectDir, "init.sh")
	if err := os.WriteFile(scriptFile, []byte(scriptContent), 0755); err != nil {
		t.Fatal(err)
	}

	// dest includes subdirectory
	configContent := fmt.Sprintf(`
import:
  - src: %s
    dest: terraform/init.sh

tasks:
  task1:
    command:
      - echo hello
`, scriptFile)

	configFile := filepath.Join(projectDir, "eirctl.yaml")
	if err := os.WriteFile(configFile, []byte(configContent), 0644); err != nil {
		t.Fatal(err)
	}

	cl := config.NewConfigLoader(config.NewConfig())
	cl.WithDir(projectDir)
	_, err = cl.Load(configFile)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	destPath := filepath.Join(projectDir, "terraform", "init.sh")
	content, err := os.ReadFile(destPath)
	if err != nil {
		t.Fatalf("expected file at %s, got error: %v", destPath, err)
	}
	if string(content) != scriptContent {
		t.Errorf("got %q, wanted %q", string(content), scriptContent)
	}
}

func Test_ImportFiles_URL(t *testing.T) {
	isolateConfigTestHome(t)
	scriptContent := "#!/bin/bash\necho from url\n"
	testSrv := importTLSServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(200)
		w.Write([]byte(scriptContent))
	}))

	projectDir, err := os.MkdirTemp("", "import-files-url-*")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(projectDir)

	configContent := fmt.Sprintf(`
import:
  - src: %s/scripts/deploy.sh
    dest: deploy.sh

tasks:
  task1:
    command:
      - echo hello
`, testSrv.URL)

	configFile := filepath.Join(projectDir, "eirctl.yaml")
	if err := os.WriteFile(configFile, []byte(configContent), 0644); err != nil {
		t.Fatal(err)
	}

	cl := config.NewConfigLoader(config.NewConfig())
	cl.WithDir(projectDir)
	_, err = cl.Load(configFile)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	destPath := filepath.Join(projectDir, "deploy.sh")
	content, err := os.ReadFile(destPath)
	if err != nil {
		t.Fatalf("expected file at %s, got error: %v", destPath, err)
	}
	if string(content) != scriptContent {
		t.Errorf("got %q, wanted %q", string(content), scriptContent)
	}
}

func Test_ImportFiles_Git(t *testing.T) {
	t.Setenv("EIRCTL_ALLOW_LEGACY_GIT", "")
	scriptContent := "#!/bin/bash\necho from git\n"
	_, dir := createFilesystemTestRepo(t, map[string]string{
		"scripts/deploy.sh": scriptContent,
	}, "")
	defer os.RemoveAll(dir)

	projectDir, err := os.MkdirTemp("", "import-files-git-*")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(projectDir)

	configContent := fmt.Sprintf(`
import:
  - src: git::file://%s//scripts/deploy.sh
    dest: deploy.sh

tasks:
  task1:
    command:
      - echo hello
`, dir)

	configFile := filepath.Join(projectDir, "eirctl.yaml")
	if err := os.WriteFile(configFile, []byte(configContent), 0644); err != nil {
		t.Fatal(err)
	}

	cl := config.NewConfigLoader(config.NewConfig())
	cl.WithDir(projectDir)
	_, err = cl.Load(configFile)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	destPath := filepath.Join(projectDir, "deploy.sh")
	content, err := os.ReadFile(destPath)
	if err != nil {
		t.Fatalf("expected file at %s, got error: %v", destPath, err)
	}
	if string(content) != scriptContent {
		t.Errorf("got %q, wanted %q", string(content), scriptContent)
	}
}

func Test_ImportFiles_EmptySrc(t *testing.T) {
	projectDir, err := os.MkdirTemp("", "import-files-empty-src-*")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(projectDir)

	configContent := `
import:
  - src: ""
    dest: deploy.sh

tasks:
  task1:
    command:
      - echo hello
`

	configFile := filepath.Join(projectDir, "eirctl.yaml")
	if err := os.WriteFile(configFile, []byte(configContent), 0644); err != nil {
		t.Fatal(err)
	}

	cl := config.NewConfigLoader(config.NewConfig())
	cl.WithDir(projectDir)
	_, err = cl.Load(configFile)
	if err == nil {
		t.Fatal("expected error for empty src")
	}
	if !errors.Is(err, schema.ErrSrcEmpty) {
		t.Errorf("incorrect error type, got %v, wanted %v", err, schema.ErrSrcEmpty)
	}
}

func Test_ImportFiles_NoImportFiles(t *testing.T) {
	// Ensure no error when no file imports are present
	projectDir, err := os.MkdirTemp("", "import-files-none-*")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(projectDir)

	configContent := `
tasks:
  task1:
    command:
      - echo hello
`

	configFile := filepath.Join(projectDir, "eirctl.yaml")
	if err := os.WriteFile(configFile, []byte(configContent), 0644); err != nil {
		t.Fatal(err)
	}

	cl := config.NewConfigLoader(config.NewConfig())
	cl.WithDir(projectDir)
	_, err = cl.Load(configFile)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

func Test_ImportFiles_PathTraversal(t *testing.T) {
	projectDir, err := os.MkdirTemp("", "import-files-traversal-*")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(projectDir)

	scriptContent := "#!/bin/bash\necho pwned\n"
	scriptFile := filepath.Join(projectDir, "evil.sh")
	if err := os.WriteFile(scriptFile, []byte(scriptContent), 0755); err != nil {
		t.Fatal(err)
	}

	configContent := fmt.Sprintf(`
import:
  - src: %s
    dest: ../../../etc/evil.sh

tasks:
  task1:
    command:
      - echo hello
`, scriptFile)

	configFile := filepath.Join(projectDir, "eirctl.yaml")
	if err := os.WriteFile(configFile, []byte(configContent), 0644); err != nil {
		t.Fatal(err)
	}

	cl := config.NewConfigLoader(config.NewConfig())
	cl.WithDir(projectDir)
	_, err = cl.Load(configFile)
	if err == nil {
		t.Fatal("expected error for path traversal in dest")
	}
	if !errors.Is(err, config.ErrPathTraversal) {
		t.Errorf("incorrect error type, got %v, wanted %v", err, config.ErrPathTraversal)
	}
}

// sha256Hex computes the SHA-256 hex digest of content.
func sha256Hex(content []byte) string {
	h := sha256.Sum256(content)
	return hex.EncodeToString(h[:])
}

func Test_ImportFiles_HashMatch(t *testing.T) {
	projectDir, err := os.MkdirTemp("", "import-hash-match-*")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(projectDir)

	scriptContent := []byte("#!/bin/bash\necho secure\n")
	scriptFile := filepath.Join(projectDir, "secure.sh")
	if err := os.WriteFile(scriptFile, scriptContent, 0755); err != nil {
		t.Fatal(err)
	}

	hash := "sha256:" + sha256Hex(scriptContent)

	configContent := fmt.Sprintf(`
import:
  - src: %s
    dest: secure.sh
    hash: %s

tasks:
  task1:
    command:
      - echo hello
`, scriptFile, hash)

	configFile := filepath.Join(projectDir, "eirctl.yaml")
	if err := os.WriteFile(configFile, []byte(configContent), 0644); err != nil {
		t.Fatal(err)
	}

	cl := config.NewConfigLoader(config.NewConfig())
	cl.WithDir(projectDir)
	_, err = cl.Load(configFile)
	if err != nil {
		t.Fatalf("expected no error for matching hash, got: %v", err)
	}

	destPath := filepath.Join(projectDir, "secure.sh")
	content, err := os.ReadFile(destPath)
	if err != nil {
		t.Fatalf("expected file at %s, got error: %v", destPath, err)
	}
	if string(content) != string(scriptContent) {
		t.Errorf("got %q, wanted %q", string(content), string(scriptContent))
	}
}

func Test_ImportFiles_HashMismatch(t *testing.T) {
	projectDir, err := os.MkdirTemp("", "import-hash-mismatch-*")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(projectDir)

	scriptContent := []byte("#!/bin/bash\necho tampered\n")
	scriptFile := filepath.Join(projectDir, "tampered.sh")
	if err := os.WriteFile(scriptFile, scriptContent, 0755); err != nil {
		t.Fatal(err)
	}

	// Use a deliberately wrong hash
	wrongHash := "sha256:0000000000000000000000000000000000000000000000000000000000000000"

	configContent := fmt.Sprintf(`
import:
  - src: %s
    dest: tampered.sh
    hash: %s

tasks:
  task1:
    command:
      - echo hello
`, scriptFile, wrongHash)

	configFile := filepath.Join(projectDir, "eirctl.yaml")
	if err := os.WriteFile(configFile, []byte(configContent), 0644); err != nil {
		t.Fatal(err)
	}

	cl := config.NewConfigLoader(config.NewConfig())
	cl.WithDir(projectDir)
	_, err = cl.Load(configFile)
	if err == nil {
		t.Fatal("expected error for hash mismatch, got nil")
	}
	if !errors.Is(err, config.ErrHashMismatch) {
		t.Errorf("expected ErrHashMismatch, got: %v", err)
	}
}

func Test_ImportFiles_UnsupportedHashAlgorithm(t *testing.T) {
	projectDir, err := os.MkdirTemp("", "import-hash-unsupported-*")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(projectDir)

	scriptContent := []byte("#!/bin/bash\necho algo\n")
	scriptFile := filepath.Join(projectDir, "algo.sh")
	if err := os.WriteFile(scriptFile, scriptContent, 0755); err != nil {
		t.Fatal(err)
	}

	configContent := fmt.Sprintf(`
import:
  - src: %s
    dest: algo.sh
    hash: md5:d41d8cd98f00b204e9800998ecf8427e

tasks:
  task1:
    command:
      - echo hello
`, scriptFile)

	configFile := filepath.Join(projectDir, "eirctl.yaml")
	if err := os.WriteFile(configFile, []byte(configContent), 0644); err != nil {
		t.Fatal(err)
	}

	cl := config.NewConfigLoader(config.NewConfig())
	cl.WithDir(projectDir)
	_, err = cl.Load(configFile)
	if err == nil {
		t.Fatal("expected error for unsupported hash algorithm, got nil")
	}
	if !errors.Is(err, schema.ErrUnsupportedHashAlgorithm) {
		t.Errorf("expected ErrUnsupportedHashAlgorithm, got: %v", err)
	}
}

func Test_ImportFiles_HashBadFormat(t *testing.T) {
	projectDir, err := os.MkdirTemp("", "import-hash-badformat-*")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(projectDir)

	scriptContent := []byte("#!/bin/bash\necho badformat\n")
	scriptFile := filepath.Join(projectDir, "bad.sh")
	if err := os.WriteFile(scriptFile, scriptContent, 0755); err != nil {
		t.Fatal(err)
	}

	configContent := fmt.Sprintf(`
import:
  - src: %s
    dest: bad.sh
    hash: nocolon

tasks:
  task1:
    command:
      - echo hello
`, scriptFile)

	configFile := filepath.Join(projectDir, "eirctl.yaml")
	if err := os.WriteFile(configFile, []byte(configContent), 0644); err != nil {
		t.Fatal(err)
	}

	cl := config.NewConfigLoader(config.NewConfig())
	cl.WithDir(projectDir)
	_, err = cl.Load(configFile)
	if err == nil {
		t.Fatal("expected error for bad hash format, got nil")
	}
	if !errors.Is(err, schema.ErrUnsupportedHashFormat) {
		t.Errorf("expected ErrUnsupportedHashFormat, got: %v", err)
	}
}

func Test_ImportFiles_NoHashSkipsVerification(t *testing.T) {
	projectDir, err := os.MkdirTemp("", "import-nohash-*")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(projectDir)

	scriptContent := []byte("#!/bin/bash\necho nohash\n")
	scriptFile := filepath.Join(projectDir, "nohash.sh")
	if err := os.WriteFile(scriptFile, scriptContent, 0755); err != nil {
		t.Fatal(err)
	}

	// No hash field — should succeed without verification
	configContent := fmt.Sprintf(`
import:
  - src: %s
    dest: nohash.sh

tasks:
  task1:
    command:
      - echo hello
`, scriptFile)

	configFile := filepath.Join(projectDir, "eirctl.yaml")
	if err := os.WriteFile(configFile, []byte(configContent), 0644); err != nil {
		t.Fatal(err)
	}

	cl := config.NewConfigLoader(config.NewConfig())
	cl.WithDir(projectDir)
	_, err = cl.Load(configFile)
	if err != nil {
		t.Fatalf("expected no error when hash is omitted, got: %v", err)
	}
}

func Test_UnifiedImport_MixedStringAndObject(t *testing.T) {
	// Create a project dir with a shared config and a script file
	projectDir, err := os.MkdirTemp("", "unified-import-*")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(projectDir)

	// Create a shared config to import as string
	sharedConfig := `
tasks:
  shared_task:
    command:
      - echo shared
`
	sharedFile := filepath.Join(projectDir, "shared.yaml")
	if err := os.WriteFile(sharedFile, []byte(sharedConfig), 0644); err != nil {
		t.Fatal(err)
	}

	// Create a script to import as file
	scriptContent := []byte("#!/bin/bash\necho from unified\n")
	scriptFile := filepath.Join(projectDir, "deploy.sh")
	if err := os.WriteFile(scriptFile, scriptContent, 0755); err != nil {
		t.Fatal(err)
	}

	hash := "sha256:" + sha256Hex(scriptContent)

	// Unified import: string entry (config) + object entry (file import with hash)
	configContent := fmt.Sprintf(`
import:
  - shared.yaml
  - src: %s
    dest: deploy.sh
    hash: %s

tasks:
  main_task:
    command:
      - echo main
`, scriptFile, hash)

	configFile := filepath.Join(projectDir, "eirctl.yaml")
	if err := os.WriteFile(configFile, []byte(configContent), 0644); err != nil {
		t.Fatal(err)
	}

	cl := config.NewConfigLoader(config.NewConfig())
	cl.WithDir(projectDir)
	cfg, err := cl.Load(configFile)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// Verify the shared config task was imported
	if _, ok := cfg.Tasks["shared_task"]; !ok {
		t.Error("expected shared_task from config import")
	}
	if _, ok := cfg.Tasks["main_task"]; !ok {
		t.Error("expected main_task from main config")
	}

	// Verify the file was written
	destPath := filepath.Join(projectDir, "deploy.sh")
	content, err := os.ReadFile(destPath)
	if err != nil {
		t.Fatalf("expected file at %s, got error: %v", destPath, err)
	}
	if string(content) != string(scriptContent) {
		t.Errorf("got %q, wanted %q", string(content), string(scriptContent))
	}
}

func Test_UnifiedImport_ObjectConfigImportWithHash(t *testing.T) {
	projectDir, err := os.MkdirTemp("", "unified-config-hash-*")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(projectDir)

	sharedConfig := `
tasks:
  hashed_task:
    command:
      - echo hashed
`
	sharedFile := filepath.Join(projectDir, "hashed.yaml")
	if err := os.WriteFile(sharedFile, []byte(sharedConfig), 0644); err != nil {
		t.Fatal(err)
	}

	// Object form without dest — treated as config import
	configContent := fmt.Sprintf(`
import:
  - src: %s
    hash: sha256:%s

tasks:
  main_task:
    command:
      - echo main
`, sharedFile, sha256Hex([]byte(sharedConfig)))

	configFile := filepath.Join(projectDir, "eirctl.yaml")
	if err := os.WriteFile(configFile, []byte(configContent), 0644); err != nil {
		t.Fatal(err)
	}

	cl := config.NewConfigLoader(config.NewConfig())
	cl.WithDir(projectDir)
	cfg, err := cl.Load(configFile)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if _, ok := cfg.Tasks["hashed_task"]; !ok {
		t.Error("expected hashed_task from config import via object form")
	}
	if err := os.WriteFile(sharedFile, []byte(sharedConfig+"\n# changed"), 0644); err != nil {
		t.Fatal(err)
	}
	cl = config.NewConfigLoader(config.NewConfig())
	if _, err := cl.Load(configFile); !errors.Is(err, config.ErrHashMismatch) {
		t.Fatalf("changed import: got %v, want integrity error", err)
	}
}

func TestRemoteConfigImportIntegrity(t *testing.T) {
	isolateConfigTestHome(t)
	content := []byte("tasks:\n  remote:\n    command: echo remote\n")
	remote := importTLSServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(content)
	}))
	importer := filepath.Join(t.TempDir(), "eirctl.yaml")
	writeConfig := func(imports string) {
		t.Helper()
		if err := os.WriteFile(importer, []byte("import:\n"+imports), 0600); err != nil {
			t.Fatal(err)
		}
	}
	load := func() error {
		t.Helper()
		cl := config.NewConfigLoader(config.NewConfig())
		_, err := cl.Load(importer)
		return err
	}
	cachePath := config.GetCachePath(os.Getenv("HOME"), remote.URL)
	valid := fmt.Sprintf("  - src: %s\n    hash: sha256:%s\n", remote.URL, sha256Hex(content))
	writeConfig(fmt.Sprintf("  - src: %s\n    hash: sha256:%s\n", remote.URL, sha256Hex([]byte("wrong"))))
	if err := load(); !errors.Is(err, config.ErrHashMismatch) {
		t.Fatalf("fresh mismatch: got %v", err)
	}
	if _, err := os.Stat(cachePath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unverified content was cached: %v", err)
	}
	writeConfig(valid)
	if err := load(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cachePath, append(content, '#'), 0600); err != nil {
		t.Fatal(err)
	}
	if err := load(); !errors.Is(err, config.ErrHashMismatch) {
		t.Fatalf("cached mismatch must fail, not refetch: %v", err)
	}
	if err := os.WriteFile(cachePath, content, 0600); err != nil {
		t.Fatal(err)
	}
	writeConfig(valid + fmt.Sprintf("  - %s\n", remote.URL))
	if err := load(); err == nil || !strings.Contains(err.Error(), "conflicting integrity hashes") {
		t.Fatalf("conflicting duplicate import: got %v", err)
	}
}

func TestImportsRejectPlainHTTPBeforeCache(t *testing.T) {
	isolateConfigTestHome(t)
	local := filepath.Join(t.TempDir(), "eirctl.yaml")
	for _, source := range []string{"http://example.test/config.yaml", "git::http://example.test/repo//config.yaml"} {
		if err := os.WriteFile(local, fmt.Appendf(nil, "import:\n  - %s\n", source), 0600); err != nil {
			t.Fatal(err)
		}
		cache := config.NewCache(os.Getenv("HOME"))
		if err := cache.Store(source, strings.NewReader("tasks:\n  test:\n    command: echo test\n")); err != nil {
			t.Fatal(err)
		}
		cl := config.NewConfigLoader(config.NewConfig())
		if _, err := cl.Load(local); !errors.Is(err, securehttp.ErrHTTPSRequired) {
			t.Fatalf("%s: got %v, want HTTPS requirement", source, err)
		}
	}
}

func TestPreviouslyCachedRemoteImportsRemainAvailable(t *testing.T) {
	isolateConfigTestHome(t)
	t.Setenv("EIRCTL_SSH_STRICT", "")
	content := []byte("tasks:\n  cached:\n    command: echo cached\n")
	for _, source := range []string{
		"https://example.test/config.yaml",
		"git::https://example.test/repo//config.yaml",
		"git::ssh://example.test/repo//config.yaml",
	} {
		for _, pinned := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/pinned=%t", source, pinned), func(t *testing.T) {
				cachePath := filepath.Join(os.Getenv("HOME"), ".eirctl", "cache", utils.EncodeBase62(source))
				if err := os.MkdirAll(filepath.Dir(cachePath), 0755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(cachePath, content, 0600); err != nil {
					t.Fatal(err)
				}
				importer := filepath.Join(t.TempDir(), "eirctl.yaml")
				importConfig := fmt.Sprintf("import:\n  - src: %s\n", source)
				if pinned {
					importConfig += fmt.Sprintf("    hash: sha256:%s\n", sha256Hex(content))
				}
				if err := os.WriteFile(importer, []byte(importConfig), 0600); err != nil {
					t.Fatal(err)
				}
				load := func() (*config.Config, error) {
					cl := config.NewConfigLoader(config.NewConfig())
					return cl.Load(importer)
				}
				cfg, err := load()
				if err != nil || cfg == nil || cfg.Tasks["cached"] == nil {
					t.Fatalf("previously cached import not loaded: %v", err)
				}
				if pinned {
					if err := os.WriteFile(cachePath, append(content, '#'), 0600); err != nil {
						t.Fatal(err)
					}
					if _, err := load(); !errors.Is(err, config.ErrHashMismatch) {
						t.Fatalf("modified cached import: got %v, want integrity error", err)
					}
				}
			})
		}
	}
}

func TestCachedGitFileImportsRejectNestedTransports(t *testing.T) {
	isolateConfigTestHome(t)
	t.Setenv("EIRCTL_SSH_STRICT", "true")
	cache := config.NewCache(os.Getenv("HOME"))
	for _, source := range []string{
		"git::file://ssh://example.test/repo//config.yaml",
		"git::file://http://example.test/repo//config.yaml",
	} {
		t.Run(source, func(t *testing.T) {
			if err := cache.Store(source, strings.NewReader("tasks:\n  cached:\n    command: echo cached\n")); err != nil {
				t.Fatal(err)
			}
			if _, err := config.NewGitSource(schema.ImportEntry{Src: source}); !errors.Is(err, config.ErrIncorrectlyFormattedGit) {
				t.Fatalf("constructor: got %v, want invalid Git import", err)
			}
			local := filepath.Join(t.TempDir(), "eirctl.yaml")
			if err := os.WriteFile(local, fmt.Appendf(nil, "import:\n  - %s\n", source), 0600); err != nil {
				t.Fatal(err)
			}
			cl := config.NewConfigLoader(config.NewConfig())
			if _, err := cl.Load(local); !errors.Is(err, config.ErrIncorrectlyFormattedGit) {
				t.Fatalf("cached import: got %v, want invalid Git import", err)
			}
		})
	}
}

func TestGitImportsUseCacheWithoutOptIn(t *testing.T) {
	isolateConfigTestHome(t)
	t.Setenv("EIRCTL_ALLOW_LEGACY_GIT", "")
	t.Setenv("EIRCTL_SSH_STRICT", "")
	local := filepath.Join(t.TempDir(), "eirctl.yaml")
	cache := config.NewCache(os.Getenv("HOME"))
	content := "tasks:\n  cached:\n    command: echo cached\n"
	for _, source := range []string{
		"git::file:///example/repo//config.yaml",
		"git::https://example.test/repo//config.yaml",
		"git::ssh://example.test/repo//config.yaml",
	} {
		t.Run(source, func(t *testing.T) {
			if err := os.WriteFile(local, fmt.Appendf(nil, "import:\n  - src: %s\n    hash: sha256:%s\n", source, sha256Hex([]byte(content))), 0600); err != nil {
				t.Fatal(err)
			}
			load := func() (*config.Config, error) {
				cl := config.NewConfigLoader(config.NewConfig())
				return cl.Load(local)
			}
			if err := cache.Store(source, strings.NewReader(content)); err != nil {
				t.Fatal(err)
			}
			cfg, err := load()
			if err != nil || cfg == nil || cfg.Tasks["cached"] == nil {
				t.Fatalf("cached import not loaded: %v", err)
			}
			if err := cache.Store(source, strings.NewReader(content+"# modified\n")); err != nil {
				t.Fatal(err)
			}
			if _, err := load(); !errors.Is(err, config.ErrHashMismatch) {
				t.Fatalf("modified cached import: got %v, want integrity error", err)
			}
		})
	}
}

func Test_UnifiedImport_FileImportHashMismatch(t *testing.T) {
	projectDir, err := os.MkdirTemp("", "unified-file-hash-mismatch-*")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(projectDir)

	scriptContent := []byte("#!/bin/bash\necho bad\n")
	scriptFile := filepath.Join(projectDir, "bad.sh")
	if err := os.WriteFile(scriptFile, scriptContent, 0755); err != nil {
		t.Fatal(err)
	}

	configContent := fmt.Sprintf(`
import:
  - src: %s
    dest: bad.sh
    hash: sha256:0000000000000000000000000000000000000000000000000000000000000000

tasks:
  task1:
    command:
      - echo hello
`, scriptFile)

	configFile := filepath.Join(projectDir, "eirctl.yaml")
	if err := os.WriteFile(configFile, []byte(configContent), 0644); err != nil {
		t.Fatal(err)
	}

	cl := config.NewConfigLoader(config.NewConfig())
	cl.WithDir(projectDir)
	_, err = cl.Load(configFile)
	if err == nil {
		t.Fatal("expected error for hash mismatch in unified import")
	}
	if !errors.Is(err, config.ErrHashMismatch) {
		t.Errorf("expected ErrHashMismatch, got: %v", err)
	}
}

func Test_UnifiedImport_BackwardCompatStringOnly(t *testing.T) {
	// Ensure pure string imports still work (backward compatibility)
	projectDir, err := os.MkdirTemp("", "unified-compat-*")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(projectDir)

	sharedConfig := `
tasks:
  compat_task:
    command:
      - echo compat
`
	sharedFile := filepath.Join(projectDir, "compat.yaml")
	if err := os.WriteFile(sharedFile, []byte(sharedConfig), 0644); err != nil {
		t.Fatal(err)
	}

	configContent := `
import:
  - compat.yaml

tasks:
  main_task:
    command:
      - echo main
`

	configFile := filepath.Join(projectDir, "eirctl.yaml")
	if err := os.WriteFile(configFile, []byte(configContent), 0644); err != nil {
		t.Fatal(err)
	}

	cl := config.NewConfigLoader(config.NewConfig())
	cl.WithDir(projectDir)
	cfg, err := cl.Load(configFile)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if _, ok := cfg.Tasks["compat_task"]; !ok {
		t.Error("expected compat_task from string config import")
	}
	if _, ok := cfg.Tasks["main_task"]; !ok {
		t.Error("expected main_task from main config")
	}
}

func Test_Load_WithExtraImportsOverridesExistingEntries(t *testing.T) {
	projectDir, err := os.MkdirTemp("", "load-extra-imports-*")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(projectDir)

	baseConfig := `
contexts:
  env:
    variables:
      Value: base

tasks:
  task1:
    context: env
    command:
      - echo base
`
	baseFile := filepath.Join(projectDir, "eirctl.yaml")
	if err := os.WriteFile(baseFile, []byte(baseConfig), 0644); err != nil {
		t.Fatal(err)
	}

	overrideConfig := `
contexts:
  env:
    variables:
      Value: override

tasks:
  task2:
    command:
      - echo override
`
	overrideFile := filepath.Join(projectDir, "override.yaml")
	if err := os.WriteFile(overrideFile, []byte(overrideConfig), 0644); err != nil {
		t.Fatal(err)
	}

	cl := config.NewConfigLoader(config.NewConfig())
	cl.WithDir(projectDir)
	cfg, err := cl.Load(baseFile, overrideFile)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if got := cfg.Contexts["env"].Variables.Get("Value"); got != "override" {
		t.Fatalf("expected CLI import to override context variable, got %v", got)
	}
	if _, ok := cfg.Tasks["task1"]; !ok {
		t.Error("expected task1 from base config")
	}
	if _, ok := cfg.Tasks["task2"]; !ok {
		t.Error("expected task2 from extra import")
	}
}

func Test_ImportFiles_URL_Non200Status(t *testing.T) {
	isolateConfigTestHome(t)
	testSrv := importTLSServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}))

	projectDir, err := os.MkdirTemp("", "import-url-404-*")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(projectDir)

	configContent := fmt.Sprintf(`
import:
  - src: %s/scripts/deploy.sh
    dest: deploy.sh

tasks:
  task1:
    command:
      - echo hello
`, testSrv.URL)

	configFile := filepath.Join(projectDir, "eirctl.yaml")
	if err := os.WriteFile(configFile, []byte(configContent), 0644); err != nil {
		t.Fatal(err)
	}

	cl := config.NewConfigLoader(config.NewConfig())
	cl.WithDir(projectDir)
	_, err = cl.Load(configFile)
	if err == nil {
		t.Fatal("expected error for non-200 HTTP response")
	}
	if !errors.Is(err, config.ErrImportFileFailed) {
		t.Errorf("expected ErrImportFileFailed, got: %v", err)
	}
}

func Test_ImportFiles_LocalFileNotFound(t *testing.T) {
	projectDir, err := os.MkdirTemp("", "import-notfound-*")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(projectDir)

	configContent := `
import:
  - src: nonexistent-script.sh
    dest: deploy.sh

tasks:
  task1:
    command:
      - echo hello
`

	configFile := filepath.Join(projectDir, "eirctl.yaml")
	if err := os.WriteFile(configFile, []byte(configContent), 0644); err != nil {
		t.Fatal(err)
	}

	cl := config.NewConfigLoader(config.NewConfig())
	cl.WithDir(projectDir)
	_, err = cl.Load(configFile)
	if err == nil {
		t.Fatal("expected error for missing local file")
	}
	if !errors.Is(err, config.ErrImportFileFailed) {
		t.Errorf("expected ErrImportFileFailed, got: %v", err)
	}
}

func Test_VerifyHash_error(t *testing.T) {
	t.Run("unknown hash type", func(t *testing.T) {
		err := config.VerifyHash([]byte(`fooo`), schema.HashType("unknown"), "fooo123")
		if err == nil {
			t.Error("failed to throw an error")
		}
	})
}
