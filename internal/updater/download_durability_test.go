package updater

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/kjanat/udm-iptv/internal/filemode"
)

var errInjectedDownloadReplacementFailure = errors.New("injected download replacement failure")

type downloadReplacement struct {
	path    string
	content []byte
	mode    os.FileMode
}

func observeDownloadReplacements(t *testing.T, failure error) *[]downloadReplacement {
	t.Helper()
	var replacements []downloadReplacement
	previous := replaceDownloadedFileAtomicallyFromReader
	replaceDownloadedFileAtomicallyFromReader = func(path string, source io.Reader, mode os.FileMode) error {
		content, err := io.ReadAll(source)
		if err != nil {
			t.Fatal(err)
		}
		replacements = append(replacements, downloadReplacement{path: path, content: content, mode: mode})
		if failure != nil {
			return failure
		}

		return previous(path, bytes.NewReader(content), mode)
	}
	t.Cleanup(func() { replaceDownloadedFileAtomicallyFromReader = previous })

	return &replacements
}

func clientServingDownloadBody(body string) *http.Client {
	return &http.Client{Transport: roundTripFunc(func(request *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Status: "200 OK", Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header), Request: request}, nil
	})}
}

func requireOnlyDownloadedFile(t *testing.T, directory, name, content string, mode os.FileMode) {
	t.Helper()
	path := filepath.Join(directory, name)
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != content || info.Mode().Perm() != mode {
		t.Fatalf("downloaded %q with mode %v, want %q with mode %v", got, info.Mode().Perm(), content, mode)
	}
	entries, err := os.ReadDir(directory)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 {
		t.Fatalf("download directory holds %v, want only %s", entries, name)
	}
}

func TestDownloadReplacesTheTargetThroughTheDurableAtomicFileWrite(t *testing.T) {
	directory := t.TempDir()
	target := filepath.Join(directory, "asset")
	replacements := observeDownloadReplacements(t, nil)
	if err := download(context.Background(), clientServingDownloadBody("asset"), "https://github.com/kjanat/udm-iptv/releases/download/v1/asset", target, filemode.Executable); err != nil {
		t.Fatal(err)
	}
	want := []downloadReplacement{{path: target, content: []byte("asset"), mode: filemode.Executable}}
	if !reflect.DeepEqual(*replacements, want) {
		t.Fatalf("download replacements %+v, want %+v", *replacements, want)
	}
	requireOnlyDownloadedFile(t, directory, "asset", "asset", filemode.Executable)
}

func TestDownloadReportsAFailedReplacementWithTheAddressWithoutItsQuery(t *testing.T) {
	directory := t.TempDir()
	target := filepath.Join(directory, "asset")
	observeDownloadReplacements(t, errInjectedDownloadReplacementFailure)
	err := download(context.Background(), clientServingDownloadBody("asset"), "https://objects.example/asset?signature=secret", target, filemode.PrivateFile)
	if !errors.Is(err, errInjectedDownloadReplacementFailure) {
		t.Fatalf("download returned %v, want the injected replacement failure", err)
	}
	if message := err.Error(); !strings.Contains(message, "https://objects.example/asset") || strings.Contains(message, "secret") {
		t.Fatalf("download error %q, want the address without its signature", message)
	}
	if _, err := os.Lstat(target); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("download target exists after a failed replacement: %v", err)
	}
}
