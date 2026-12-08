package helm

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/nimeshbuilds/cluster-replica/internal/catalog"
	"helm.sh/helm/v4/pkg/chart"
	"helm.sh/helm/v4/pkg/chart/loader"
)

const maxArchiveBytes = 4 << 20

// LoadChart accepts administrator-supplied archives or the entry's fixed
// upstream URL. With archives, it uses the one whose SHA-256 equals the entry's
// pin and never falls back to a download. A CR cannot supply a URL or path.
func LoadChart(ctx context.Context, entry catalog.Entry, paths ...string) (chart.Charter, error) {
	if entry.ChartURL == "" || len(entry.ChartSHA256) != 64 {
		return nil, errors.New("profile has no pinned chart")
	}
	if len(paths) > 0 {
		for _, path := range paths {
			f, err := os.Open(path)
			if err != nil {
				return nil, err
			}
			data, err := readArchive(f)
			f.Close()
			if err != nil {
				return nil, err
			}
			if digest(data) == entry.ChartSHA256 {
				return loader.LoadArchive(bytes.NewReader(data))
			}
		}
		return nil, fmt.Errorf("chart SHA-256 mismatch")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, entry.ChartURL, nil)
	if err != nil {
		return nil, err
	}
	res, err := (&http.Client{Timeout: 30 * time.Second}).Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("chart download returned HTTP %d", res.StatusCode)
	}
	data, err := readArchive(res.Body)
	if err != nil {
		return nil, err
	}
	if digest(data) != entry.ChartSHA256 {
		return nil, fmt.Errorf("chart SHA-256 mismatch")
	}
	return loader.LoadArchive(bytes.NewReader(data))
}

func readArchive(body io.Reader) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(body, maxArchiveBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxArchiveBytes {
		return nil, fmt.Errorf("chart exceeds archive size limit")
	}
	return data, nil
}

func digest(data []byte) string { return fmt.Sprintf("%x", sha256.Sum256(data)) }

// ChartPaths collects repeated --chart-path flags. A single flag behaves as it
// always has; an empty value adds nothing, matching the former empty default.
type ChartPaths []string

func (c *ChartPaths) String() string {
	if c == nil {
		return ""
	}
	return strings.Join(*c, ",")
}

func (c *ChartPaths) Set(value string) error {
	if value != "" {
		*c = append(*c, value)
	}
	return nil
}
