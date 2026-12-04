package reconciler

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"sync/atomic"
	"testing"

	"github.com/fluxcd/pkg/http/fetch"
	fluxtar "github.com/fluxcd/pkg/tar"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestArchiveFetcher_Fetch(t *testing.T) {
	t.Parallel()
	artifact := testArchive(t, 32)
	sum := sha256.Sum256(artifact)
	for _, tt := range []struct {
		name    string
		digest  string
		retry   bool
		wantErr error
	}{
		{name: "verified archive", digest: fmt.Sprintf("sha256:%x", sum)},
		{name: "legacy SHA256 digest", digest: fmt.Sprintf("%x", sum)},
		{name: "digest mismatch", digest: fmt.Sprintf("sha256:%064x", 0), wantErr: fetch.ErrDigestMismatch},
		{name: "retry server error", digest: fmt.Sprintf("sha256:%x", sum), retry: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var requests atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if requests.Add(1) == 1 && tt.retry {
					w.WriteHeader(http.StatusServiceUnavailable)
					return
				}
				_, err := w.Write(artifact)
				assert.NoError(t, err)
			}))
			defer server.Close()

			dir := t.TempDir()
			err := NewArchiveFetcher().Fetch(server.URL, tt.digest, dir)
			if tt.wantErr != nil {
				require.ErrorIs(t, err, tt.wantErr)
				require.NoFileExists(t, filepath.Join(dir, "file-0"))
			} else {
				require.NoError(t, err)
				content, err := os.ReadFile(filepath.Join(dir, "file-0"))
				require.NoError(t, err)
				require.Equal(t, make([]byte, 32), content)
			}
			if tt.retry {
				require.EqualValues(t, 2, requests.Load())
			} else {
				require.EqualValues(t, 1, requests.Load())
			}
		})
	}
}

func TestArchiveFetcher_DownloadLimit(t *testing.T) {
	t.Parallel()
	artifact := testArchive(t, 32)
	for _, tt := range []struct {
		name    string
		excess  int64
		chunked bool
	}{
		{name: "at limit"},
		{name: "one byte over limit", excess: 1},
		{name: "one byte over limit without content length", excess: 1, chunked: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			size := int64(fluxtar.DefaultMaxUntarSize) + tt.excess
			// Stream padding after the tarball to test the full HTTP body budget
			// without storing a large fixture in memory.
			body := func() io.Reader {
				return io.MultiReader(bytes.NewReader(artifact), io.LimitReader(archiveZeroReader{}, size-int64(len(artifact))))
			}
			hash := sha256.New()
			_, err := io.Copy(hash, body())
			require.NoError(t, err)
			digest := fmt.Sprintf("sha256:%x", hash.Sum(nil))
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if tt.chunked {
					w.(http.Flusher).Flush()
				} else {
					w.Header().Set("Content-Length", strconv.FormatInt(size, 10))
				}
				_, err := io.Copy(w, body())
				assert.NoError(t, err)
			}))
			defer server.Close()

			dir := t.TempDir()
			err = NewArchiveFetcher().Fetch(server.URL, digest, dir)
			if tt.excess > 0 {
				require.EqualError(t, err, fmt.Sprintf("artifact is 1 bytes greater than the max download size of %d bytes", fluxtar.DefaultMaxUntarSize))
				require.NoFileExists(t, filepath.Join(dir, "file-0"))
			} else {
				require.NoError(t, err)
				content, err := os.ReadFile(filepath.Join(dir, "file-0"))
				require.NoError(t, err)
				require.Equal(t, make([]byte, 32), content)
			}
		})
	}
}

func TestArchiveFetcher_ExtractionLimit(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name   string
		excess int64
	}{
		{name: "at limit"},
		{name: "one byte over limit across files", excess: 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			firstSize := int64(fluxtar.DefaultMaxUntarSize / 2)
			secondSize := firstSize + tt.excess
			artifact := testArchive(t, firstSize, secondSize)
			require.Less(t, len(artifact), fluxtar.DefaultMaxUntarSize)
			sum := sha256.Sum256(artifact)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, err := w.Write(artifact)
				assert.NoError(t, err)
			}))
			defer server.Close()

			dir := t.TempDir()
			err := NewArchiveFetcher().Fetch(server.URL, fmt.Sprintf("sha256:%x", sum), dir)
			if tt.excess > 0 {
				require.EqualError(t, err, fmt.Sprintf("failed to extract archive (check whether file size exceeds max download size): tar \"file-1\" is bigger than max archive size of %d bytes", fluxtar.DefaultMaxUntarSize))
				require.NoFileExists(t, filepath.Join(dir, "file-1"))
			} else {
				require.NoError(t, err)
				info, err := os.Stat(filepath.Join(dir, "file-1"))
				require.NoError(t, err)
				require.Equal(t, secondSize, info.Size())
			}
			info, err := os.Stat(filepath.Join(dir, "file-0"))
			require.NoError(t, err)
			require.Equal(t, firstSize, info.Size())
		})
	}
}

func testArchive(t *testing.T, sizes ...int64) []byte {
	t.Helper()
	var buf bytes.Buffer
	gw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gw)
	for i, size := range sizes {
		require.NoError(t, tw.WriteHeader(&tar.Header{
			Name: fmt.Sprintf("file-%d", i),
			Mode: 0o600,
			Size: size,
		}))
		_, err := io.CopyN(tw, archiveZeroReader{}, size)
		require.NoError(t, err)
	}
	require.NoError(t, tw.Close())
	require.NoError(t, gw.Close())
	return buf.Bytes()
}

type archiveZeroReader struct{}

func (archiveZeroReader) Read(p []byte) (int, error) {
	clear(p)
	return len(p), nil
}
