package updater

import (
	"context"
	"encoding/json"
	"fmt"
	"math/rand"
	"net/http"
	"strings"
	"time"
)

// Retry constants
const (
	maxRetries     = 5
	initialBackoff = 5 * time.Second
	maxBackoff     = 300 * time.Second
	backoffFactor  = 2.0
	backoffJitter  = 0.2 // 20% jitter
)

// Asset represents a release asset
type Asset struct {
	Name   string       `json:"name"`
	Size   int64        `json:"size"`
	URL    string       `json:"url"`
	Sha256 string       `json:"sha256"` // hex digest from the channel JSON; "" on older channels
	OTA    *AssetPolicy `json:"ota,omitempty"`
}

// Release represents a GitHub release
type Release struct {
	TagName      string    `json:"tag_name"`
	Name         string    `json:"name"`
	PublishedAt  time.Time `json:"published_at"`
	Prerelease   bool      `json:"prerelease"`
	Assets       []Asset   `json:"assets"`
	strictV2     bool
	capabilities map[string]bool
}

// GitHubAPI handles fetching release data from a release index
type GitHubAPI struct {
	ctx           context.Context
	baseURL       string
	selectBaseURL func(string) string
	capabilities  func() map[string]bool
	client        *http.Client
	logger        Logger
}

// Logger interface for logging
type Logger interface {
	Printf(format string, v ...any)
}

// NewGitHubAPI creates a new release index client
func NewGitHubAPI(ctx context.Context, baseURL string, logger Logger) *GitHubAPI {
	return &GitHubAPI{
		ctx:     ctx,
		baseURL: baseURL,
		client:  &http.Client{Timeout: 10 * time.Second},
		logger:  logger,
	}
}

// GetReleases fetches the release list for one channel, which is what a delta
// chain needs: it is built across several releases. Callers that only want the
// newest release for a channel use the manifest instead, which carries every
// channel in one document.
func (g *GitHubAPI) GetReleases(channel string) ([]Release, error) {
	return g.GetReleasesContext(g.ctx, channel)
}

// GetReleasesContext is GetReleases bounded by a caller-supplied context.
// The retry ladder runs to five attempts and can take over two minutes to
// give up, which is right for a background update check and wrong for
// anything a rider is waiting on: a caller with a deadline passes it here and
// gets an error as soon as the deadline passes rather than when the ladder
// runs out.
func (g *GitHubAPI) GetReleasesContext(ctx context.Context, channel string) ([]Release, error) {
	var releases []Release
	if err := g.fetch(ctx, channel+".json", &releases); err != nil {
		return nil, err
	}
	return releases, nil
}

// GetLatestByChannel fetches latest.json, the newest release of every channel in
// one document keyed by channel name.
func (g *GitHubAPI) GetLatestByChannel() (map[string]Release, error) {
	return g.GetLatestByChannelContext(g.ctx)
}

// GetLatestByChannelContext is GetLatestByChannel bounded by a caller-supplied
// context, for the same reason as GetReleasesContext.
func (g *GitHubAPI) GetLatestByChannelContext(ctx context.Context) (map[string]Release, error) {
	var manifest map[string]Release
	if err := g.fetch(ctx, "latest.json", &manifest); err != nil {
		return nil, err
	}
	return manifest, nil
}

// fetch GETs one release index document with the shared retry ladder.
func (g *GitHubAPI) fetch(ctx context.Context, name string, out any) error {
	var (
		resp      *http.Response
		err       error
		backoff   = initialBackoff
		retries   = 0
		lastError error
	)

	baseURL := g.baseURL
	if g.selectBaseURL != nil {
		baseURL = g.selectBaseURL(baseURL)
	}
	newRequest := func(base string) (*http.Request, error) {
		req, err := http.NewRequestWithContext(ctx, "GET", strings.TrimRight(base, "/")+"/"+name, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Accept", "application/vnd.github+json")
		req.Header.Set("User-Agent", "librescoot-update-service")
		return req, nil
	}
	req, err := newRequest(baseURL)
	if err != nil {
		return fmt.Errorf("failed to create request: %w", err)
	}

	// Retry loop with exponential backoff
	for retries <= maxRetries {
		// Check if context is canceled before making the request
		if ctx.Err() != nil {
			return fmt.Errorf("context canceled: %w", ctx.Err())
		}

		// Make the request
		resp, err = g.client.Do(req)
		// If request succeeded
		if err == nil && resp.StatusCode == http.StatusOK {
			defer resp.Body.Close()

			strict := strings.TrimRight(baseURL, "/") == defaultReleaseFeed+"/v2"
			if strict {
				if err := decodeStrictV2(resp.Body, out); err != nil {
					return fmt.Errorf("failed to decode v2 response: %w", err)
				}
			} else if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
				return fmt.Errorf("failed to decode response: %w", err)
			}

			if strict {
				var capabilities map[string]bool
				if g.capabilities != nil {
					capabilities = g.capabilities()
				}
				markStrictV2(out, capabilities)
			}

			// If we retried, log success after retries
			if retries > 0 {
				g.logger.Printf("Successfully fetched releases after %d retries", retries)
			}

			return nil
		}

		// Handle response cleanup if we got a response but will retry
		if resp != nil {
			_ = resp.Body.Close()
		}

		// Save the last error
		if err != nil {
			lastError = fmt.Errorf("failed to fetch releases: %w", err)
		} else {
			lastError = fmt.Errorf("unexpected status code: %d", resp.StatusCode)
		}

		// If we've reached max retries, break out of the loop
		if retries == maxRetries {
			break
		}

		// Calculate jitter (between -jitter% and +jitter%)
		jitter := 1.0 + (rand.Float64()*2-1.0)*backoffJitter

		// Apply jitter to backoff
		actualBackoff := time.Duration(float64(backoff) * jitter)

		// Log retry attempt
		g.logger.Printf("Failed to fetch releases (attempt %d/%d), retrying in %v: %v",
			retries+1, maxRetries, actualBackoff, lastError)

		// Wait before retrying
		select {
		case <-time.After(actualBackoff):
			// Continue with retry
		case <-ctx.Done():
			return fmt.Errorf("context canceled during backoff: %w", ctx.Err())
		}

		// Increase backoff for next attempt (with cap)
		backoff = min(time.Duration(float64(backoff)*backoffFactor), maxBackoff)

		retries++
	}

	// If we got here, we've exhausted all retries
	return fmt.Errorf("failed to fetch releases after %d retries: %w", maxRetries, lastError)
}
