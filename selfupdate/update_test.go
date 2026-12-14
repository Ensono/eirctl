package selfupdate_test

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/Ensono/eirctl/internal/securehttp"
	"github.com/Ensono/eirctl/output"
	"github.com/Ensono/eirctl/selfupdate"
	"github.com/spf13/cobra"
)

func specificVersionHandler(t *testing.T) http.Handler {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/download/{_...}", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Write([]byte(`version 0.11.23 downloaded`))
	})
	return mux
}

func latestVersionHandler(t *testing.T) http.Handler {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/latest/download/{_...}", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Write([]byte(`latest version downloaded`))
	})
	return mux
}

type mockCloser struct {
	io.Writer
}

type singleCloseWriter struct {
	bytes.Buffer
	closes   int
	closeErr error
}

func (w *singleCloseWriter) Close() error {
	w.closes++
	if w.closes > 1 {
		panic("writer closed more than once")
	}
	return w.closeErr
}

func (m mockCloser) Close() error {
	return nil
}

func updateTLSServer(t *testing.T, handler http.Handler) *httptest.Server {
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

func Test_Update_GetVersion(t *testing.T) {

	t.Run("download specific version", func(t *testing.T) {
		ts := updateTLSServer(t, specificVersionHandler(t))
		su := selfupdate.New("my-binary", ts.URL)
		binary := &bytes.Buffer{}
		err := su.GetVersion(context.TODO(), selfupdate.UpdateCmdFlags{Version: "0.11.23", BaseUrl: ts.URL}, mockCloser{binary})
		if err != nil {
			t.Fatal(err)
		}
		if binary.String() != "version 0.11.23 downloaded" {
			t.Fail()
		}
	})
	t.Run("download latest version", func(t *testing.T) {

		ts := updateTLSServer(t, latestVersionHandler(t))
		binary := &bytes.Buffer{}
		su := selfupdate.New("my-binary", ts.URL)
		err := su.GetVersion(context.TODO(), selfupdate.UpdateCmdFlags{Version: "latest", BaseUrl: ts.URL}, mockCloser{binary})
		if err != nil {
			t.Fatal(err)
		}
		if binary.String() != "latest version downloaded" {
			t.Fail()
		}
	})

	t.Run("with own suffix", func(t *testing.T) {

		ts := updateTLSServer(t, latestVersionHandler(t))
		binary := &bytes.Buffer{}

		su := selfupdate.New("my-binary", ts.URL, selfupdate.WithDownloadSuffix("linux-amr64-mybinary"))

		err := su.GetVersion(context.TODO(), selfupdate.UpdateCmdFlags{Version: "latest", BaseUrl: ts.URL}, mockCloser{binary})
		if err != nil {
			t.Fatal(err)
		}
		if binary.String() != "latest version downloaded" {
			t.Fail()
		}
	})

}

func TestUpdateRestoresExecutableOnRejectedTransport(t *testing.T) {
	path := filepath.Join(t.TempDir(), "eirctl")
	original := []byte("original executable")
	if err := os.WriteFile(path, original, 0755); err != nil {
		t.Fatal(err)
	}
	cmd := cmdHelper(t, io.Discard, io.Discard)
	uc := selfupdate.New("eirctl", "http://example.test", selfupdate.WithOsFsOps(mockOsFsOps{
		exec:   func() (string, error) { return path, nil },
		rename: os.Rename,
		create: func(name string) (io.WriteCloser, error) { return os.Create(name) },
	}))
	uc.AddToRootCommand(cmd)
	if err := cmd.ExecuteContext(context.Background()); !errors.Is(err, securehttp.ErrHTTPSRequired) {
		t.Fatalf("got %v, want HTTPS requirement", err)
	}
	got, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(got, original) {
		t.Fatalf("original executable not restored: got %q, err %v", got, err)
	}
}

func TestUpdateClosesWriterOnce(t *testing.T) {
	closeErr := errors.New("close failed")
	for _, tc := range []struct {
		name        string
		customFetch bool
		closeErr    error
	}{
		{name: "default fetcher"},
		{name: "custom fetcher closes writer", customFetch: true},
		{name: "custom fetcher ignores close error", customFetch: true, closeErr: closeErr},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := updateTLSServer(t, latestVersionHandler(t))
			writer := &singleCloseWriter{closeErr: tc.closeErr}
			opts := []selfupdate.Opt{selfupdate.WithOsFsOps(mockOsFsOps{
				create: func(string) (io.WriteCloser, error) { return writer, nil },
			})}
			if tc.customFetch {
				opts = append(opts, selfupdate.WithGetVersionFunc(func(_ context.Context, _ selfupdate.UpdateCmdFlags, w io.WriteCloser) error {
					_ = w.Close()
					return nil
				}))
			}
			cmd := cmdHelper(t, io.Discard, io.Discard)
			selfupdate.New("eirctl", server.URL, opts...).AddToRootCommand(cmd)
			err := cmd.ExecuteContext(context.Background())
			if !errors.Is(err, tc.closeErr) {
				t.Fatalf("got %v, want %v", err, tc.closeErr)
			}
			if writer.closes != 1 {
				t.Fatalf("got %d closes, want 1", writer.closes)
			}
		})
	}
}

type mockOsFsOps struct {
	exec   func() (string, error)
	rename func(oldpath string, newpath string) error
	create func(name string) (io.WriteCloser, error)
	chmod  func(name string, mode os.FileMode) error
}

func (o mockOsFsOps) Rename(oldpath string, newpath string) error {
	if o.rename != nil {
		return o.rename(oldpath, newpath)
	}
	return nil
}

func (o mockOsFsOps) Create(name string) (io.WriteCloser, error) {
	if o.create != nil {
		return o.create(name)
	}
	return mockCloser{&bytes.Buffer{}}, nil
}

func (o mockOsFsOps) Executable() (string, error) {
	if o.exec != nil {
		return o.exec()
	}
	return "/my/exec/binary", nil
}

func (o mockOsFsOps) Chmod(name string, mode os.FileMode) error {
	if o.chmod != nil {
		return o.chmod(name, mode)
	}
	return nil
}

func cmdHelper(t *testing.T, out, errOut io.Writer) *cobra.Command {
	t.Helper()
	rootCmd := &cobra.Command{}
	rootCmd.SetArgs([]string{"self-update"})
	rootCmd.SetErr(errOut)
	rootCmd.SetOut(out)
	return rootCmd
}

func TestUpdateCmd_RunFromRoot(t *testing.T) {

	t.Run("clean run", func(t *testing.T) {
		getFunc := func(ctx context.Context, flags selfupdate.UpdateCmdFlags, w io.WriteCloser) error {
			// You can encapsulate the entire fetch logic in a custom function
			return nil
		}
		errOut := output.NewSafeWriter(&bytes.Buffer{})
		stdOut := output.NewSafeWriter(&bytes.Buffer{})
		rootCmd := cmdHelper(t, stdOut, errOut)

		// See cmd/eirctl/eirctl.go for a more complete example
		uc := selfupdate.New("my-binary", "http://ignored.com", selfupdate.WithGetVersionFunc(getFunc), selfupdate.WithOsFsOps(mockOsFsOps{}))
		uc.AddToRootCommand(rootCmd)

		if err := rootCmd.ExecuteContext(context.TODO()); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("fails to get executable", func(t *testing.T) {
		getFunc := func(ctx context.Context, flags selfupdate.UpdateCmdFlags, w io.WriteCloser) error {
			// You can encapsulate the entire fetch logic in a custom function
			return nil
		}
		errOut := output.NewSafeWriter(&bytes.Buffer{})
		stdOut := output.NewSafeWriter(&bytes.Buffer{})
		rootCmd := cmdHelper(t, stdOut, errOut)

		// See cmd/eirctl/eirctl.go for a more complete example
		uc := selfupdate.New("my-binary", "http://ignored.com", selfupdate.WithGetVersionFunc(getFunc), selfupdate.WithOsFsOps(mockOsFsOps{exec: func() (string, error) { return "", fmt.Errorf("failed to get executable") }}))
		uc.AddToRootCommand(rootCmd)

		err := rootCmd.ExecuteContext(context.TODO())

		if err == nil {
			t.Fatal(err)
		}
	})

	t.Run("fails to get version from fetcher", func(t *testing.T) {
		getFunc := func(ctx context.Context, flags selfupdate.UpdateCmdFlags, w io.WriteCloser) error {
			// You can encapsulate the entire fetch logic in a custom function
			return fmt.Errorf("failed to fetch version")
		}
		errOut := output.NewSafeWriter(&bytes.Buffer{})
		stdOut := output.NewSafeWriter(&bytes.Buffer{})
		rootCmd := cmdHelper(t, stdOut, errOut)

		// See cmd/eirctl/eirctl.go for a more complete example
		uc := selfupdate.New("my-binary", "http://ignored.com",
			selfupdate.WithGetVersionFunc(getFunc),
			selfupdate.WithOsFsOps(mockOsFsOps{}))

		uc.AddToRootCommand(rootCmd)

		err := rootCmd.ExecuteContext(context.TODO())

		if err == nil {
			t.Fatal(err)
		}
	})
	t.Run("backup is placed in executable's directory not CWD", func(t *testing.T) {
		execPath := "/some/install/dir/eirctl"
		var gotNewPath string
		getFunc := func(ctx context.Context, flags selfupdate.UpdateCmdFlags, w io.WriteCloser) error {
			return nil
		}
		errOut := output.NewSafeWriter(&bytes.Buffer{})
		stdOut := output.NewSafeWriter(&bytes.Buffer{})
		rootCmd := cmdHelper(t, stdOut, errOut)

		uc := selfupdate.New("eirctl", "http://ignored.com",
			selfupdate.WithGetVersionFunc(getFunc),
			selfupdate.WithOsFsOps(mockOsFsOps{
				exec: func() (string, error) { return execPath, nil },
				rename: func(oldpath, newpath string) error {
					gotNewPath = newpath
					return nil
				},
			}))

		uc.AddToRootCommand(rootCmd)

		if err := rootCmd.ExecuteContext(context.TODO()); err != nil {
			t.Fatal(err)
		}

		wantDir := filepath.Dir(execPath)
		gotDir := filepath.Dir(gotNewPath)
		if gotDir != wantDir {
			t.Errorf("backup written to directory %q, want %q (got full path %q)", gotDir, wantDir, gotNewPath)
		}
	})
	t.Run("fails to prep source binary", func(t *testing.T) {
		getFunc := func(ctx context.Context, flags selfupdate.UpdateCmdFlags, w io.WriteCloser) error {
			// You can encapsulate the entire fetch logic in a custom function
			return nil
		}
		errOut := output.NewSafeWriter(&bytes.Buffer{})
		stdOut := output.NewSafeWriter(&bytes.Buffer{})
		rootCmd := cmdHelper(t, stdOut, errOut)

		// See cmd/eirctl/eirctl.go for a more complete example
		uc := selfupdate.New("my-binary", "http://ignored.com",
			selfupdate.WithGetVersionFunc(getFunc),
			selfupdate.WithOsFsOps(mockOsFsOps{
				rename: func(oldpath, newpath string) error {
					return fmt.Errorf("failed to prep binary")
				},
			}))

		uc.AddToRootCommand(rootCmd)

		err := rootCmd.ExecuteContext(context.TODO())

		if err == nil {
			t.Fatal(err)
		}
	})
	t.Run("fails to write new binary", func(t *testing.T) {
		getFunc := func(ctx context.Context, flags selfupdate.UpdateCmdFlags, w io.WriteCloser) error {
			// You can encapsulate the entire fetch logic in a custom function
			return nil
		}
		errOut := output.NewSafeWriter(&bytes.Buffer{})
		stdOut := output.NewSafeWriter(&bytes.Buffer{})
		rootCmd := cmdHelper(t, stdOut, errOut)

		// See cmd/eirctl/eirctl.go for a more complete example
		uc := selfupdate.New("my-binary", "http://ignored.com",
			selfupdate.WithGetVersionFunc(getFunc),
			selfupdate.WithOsFsOps(mockOsFsOps{
				create: func(name string) (io.WriteCloser, error) {
					return nil, fmt.Errorf("failed to write new binary")
				},
			}))

		uc.AddToRootCommand(rootCmd)

		err := rootCmd.ExecuteContext(context.TODO())

		if err == nil {
			t.Fatal(err)
		}
	})
}

// Example with custom GetVersionFunc
func ExampleUpdateCmd_withOwnGetFunc() {

	setOutput := ""
	getFunc := func(ctx context.Context, flags selfupdate.UpdateCmdFlags, w io.WriteCloser) error {
		// You can encapsulate the entire fetch logic in a custom function
		setOutput = "binary(contents....)"
		return nil
	}

	errOut := output.NewSafeWriter(&bytes.Buffer{})
	stdOut := output.NewSafeWriter(&bytes.Buffer{})
	rootCmd := cmdHelper(&testing.T{}, stdOut, errOut)

	// See cmd/eirctl/eirctl.go for a more complete example
	uc := selfupdate.New("my-binary", "http://ignored.com", selfupdate.WithGetVersionFunc(getFunc), selfupdate.WithOsFsOps(mockOsFsOps{}))
	uc.AddToRootCommand(rootCmd)

	if err := rootCmd.ExecuteContext(context.TODO()); err != nil {
		fmt.Println(err)
		return
	}

	fmt.Println(string(setOutput))
	fmt.Println(stdOut.String())

	// Output: binary(contents....)
	// my-binary has been updated
	//
}
