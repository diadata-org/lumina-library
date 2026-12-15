package utils

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/user"
	"path"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	log "github.com/sirupsen/logrus"
)

type GitHubContent struct {
	Content  string `json:"content"`
	Encoding string `json:"encoding"`
}

const (
	defaultConfigRepository = "diadata-org/decentral-feeder"
	defaultConfigPath       = "config"
)

var (
	// githubAPIBaseURL is a variable so that tests can point it to a local server.
	githubAPIBaseURL = "https://api.github.com"
	// githubHTTPClient bounds remote config requests. Without a timeout, a hanging request would
	// block startup forever, and the local fallback in GetConfig would never be reached.
	githubHTTPClient = &http.Client{Timeout: 30 * time.Second}
	// sleep is a variable so that tests don't have to wait for throttling and rate limits.
	sleep = time.Sleep
)

// githubRepoSegment matches a GitHub owner or repository name.
var githubRepoSegment = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)

var configSourceState = struct {
	mu         sync.RWMutex
	repository string // always "owner/repo"
	baseDir    string // directory that contains the config directories, "." for the repository root
}{
	repository: defaultConfigRepository,
	baseDir:    defaultConfigPath,
}

// configDirectories are the config directories in the config repository. Paths passed to
// SetConfigSource that point into one of them are reduced to the base directory.
var configDirectories = map[string]struct{}{
	"exchangePairs":        {},
	"symbolIdentification": {},
	"pools":                {},
	"feeds":                {},
}

// remoteConfigAttempts is the number of attempts to read a config file in case of transient
// errors (network errors, GitHub 5xx). There is no local fallback, so a single hiccup would
// otherwise fail the read.
const remoteConfigAttempts = 3

// errTransientRemote marks remote read errors that may succeed when retried.
var errTransientRemote = errors.New("transient error")

// SetConfigSource configures the GitHub repository and directory that all config files
// (exchangePairs, pools, symbolIdentification and feeds) are loaded from. The branch is passed
// per read (see GetConfig). Call it before any config is loaded.
//
// repository is a GitHub repository: "diadata-org/decentral-feeder",
// "github.com/diadata-org/decentral-feeder" or "https://github.com/diadata-org/decentral-feeder".
// pathWithin locates the configs within the repository. It can be the base directory
// (e.g. "config"), a config directory (e.g. "config/exchangePairs") or a config file
// (e.g. "config/exchangePairs/Binance.json"); the latter two are reduced to their base directory,
// as files are always resolved per directory and file name. Use "." or "/" for the repository root.
// Empty values select the defaults ("diadata-org/decentral-feeder", "config").
//
// On invalid input, an error is returned and the current source is kept.
func SetConfigSource(repository string, pathWithin string) error {
	repo, err := parseGitHubRepository(repository)
	if err != nil {
		return err
	}
	baseDir, err := parseConfigBaseDir(pathWithin)
	if err != nil {
		return err
	}

	configSourceState.mu.Lock()
	defer configSourceState.mu.Unlock()
	configSourceState.repository = repo
	configSourceState.baseDir = baseDir
	return nil
}

// configSource returns the repository and base directory to load configs from.
func configSource() (repository string, baseDir string) {
	configSourceState.mu.RLock()
	defer configSourceState.mu.RUnlock()
	return configSourceState.repository, configSourceState.baseDir
}

// parseGitHubRepository returns repository as "owner/repo".
func parseGitHubRepository(repository string) (string, error) {
	r := strings.TrimSpace(repository)
	if r == "" {
		return defaultConfigRepository, nil
	}
	r = strings.TrimPrefix(r, "https://")
	r = strings.TrimPrefix(r, "http://")
	r = strings.TrimPrefix(r, "www.")
	r = strings.TrimPrefix(r, "github.com/")
	r = strings.TrimSuffix(strings.Trim(r, "/"), ".git")

	parts := strings.Split(r, "/")
	if len(parts) != 2 || !githubRepoSegment.MatchString(parts[0]) || !githubRepoSegment.MatchString(parts[1]) {
		return "", fmt.Errorf("invalid config repository %q: expected a GitHub repository such as \"diadata-org/decentral-feeder\"", repository)
	}
	return r, nil
}

// parseConfigBaseDir returns the directory within the repository that contains the
// config directories.
func parseConfigBaseDir(pathWithin string) (string, error) {
	p := strings.TrimSpace(strings.ReplaceAll(pathWithin, "\\", "/"))
	if p == "" {
		return defaultConfigPath, nil
	}
	p = path.Clean(strings.Trim(p, "/"))
	if p == "" {
		p = "."
	}
	if p == ".." || strings.HasPrefix(p, "../") {
		return "", fmt.Errorf("invalid config path %q: must stay within the repository", pathWithin)
	}

	if strings.EqualFold(path.Ext(p), ".json") {
		dir := path.Dir(p)
		if _, ok := configDirectories[path.Base(dir)]; !ok {
			return "", fmt.Errorf("invalid config path %q: a file must be located in a config directory (exchangePairs, pools, symbolIdentification or feeds)", pathWithin)
		}
		p = dir
	}
	if _, ok := configDirectories[path.Base(p)]; ok {
		p = path.Dir(p)
	}
	return p, nil
}

// resolveConfigFilePath returns the slash-separated path of a config file within its repository.
func resolveConfigFilePath(baseDir string, directory string, exchange string) string {
	return path.Join(baseDir, directory, exchange+".json")
}

func GetPath(configPath string, exchange string) string {
	usr, _ := user.Current()
	dir := usr.HomeDir
	if dir == "/root" || dir == "/home" {
		return "/config/" + configPath + exchange + ".json"
	}
	return os.Getenv("GOPATH") + "/src/github.com/diadata-org/lumina-library/config/" + configPath + exchange + ".json"
}

// GetConfig reads the config file <directory>/<exchange>.json at branch from the configured
// GitHub repository (see SetConfigSource). An empty branch reads the default branch.
//
// There is deliberately no local fallback: a config that can't be read remotely is an error, so
// that a feeder never runs on a stale or wrong local copy. Transient errors are retried.
func GetConfig(directory string, exchange string, branch string) ([]byte, error) {
	var err error
	for attempt := 1; attempt <= remoteConfigAttempts; attempt++ {
		var data []byte
		data, err = readFromRemote(directory, exchange, branch)
		if err == nil {
			log.Infof("Read %s config for %s from remote", directory, exchange)
			return data, nil
		}
		if !errors.Is(err, errTransientRemote) || attempt == remoteConfigAttempts {
			break
		}
		backoff := time.Duration(attempt) * 2 * time.Second
		log.Warnf("Reading %s config for %s from remote failed (attempt %d/%d), retrying in %v: %v",
			directory, exchange, attempt, remoteConfigAttempts, backoff, err)
		sleep(backoff)
	}
	return nil, fmt.Errorf("read %s config for %s from remote: %w", directory, exchange, err)
}

func readFromRemote(directory string, exchange string, branch string) ([]byte, error) {
	repository, baseDir := configSource()
	configPath := resolveConfigFilePath(baseDir, directory, exchange)

	segments := strings.Split(configPath, "/")
	for i := range segments {
		segments[i] = url.PathEscape(segments[i])
	}
	URL := githubAPIBaseURL + "/repos/" + repository + "/contents/" + strings.Join(segments, "/")
	if branch != "" {
		URL += "?ref=" + url.QueryEscape(branch)
	}

	req, err := http.NewRequest("GET", URL, nil)
	if err != nil {
		return nil, err
	}

	// Optional authentication
	githubToken := Getenv("GITHUB_TOKEN", "")
	if githubToken != "" {
		log.Debug("Set github token for API requests.")
		req.Header.Set("Authorization", "token "+githubToken)
	}

	sleep(350 * time.Millisecond)

	resp, err := githubHTTPClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errTransientRemote, err)
	}
	defer resp.Body.Close()

	// --- Rate limit handling ---
	// Wait only if this request was actually rejected for the rate limit. A successful response
	// that used up the last request (remaining 0) is still valid.
	if wait, limited := rateLimitWait(resp); limited {
		log.Warnf("GitHub rate limit reached, waiting for refresh in %v", wait)
		resp.Body.Close()
		sleep(wait)

		resp, err = githubHTTPClient.Do(req)
		if err != nil {
			return nil, fmt.Errorf("%w: %w", errTransientRemote, err)
		}
		defer resp.Body.Close()
	}

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		err := fmt.Errorf("GitHub API error for %s: %s\n%s", URL, resp.Status, string(body))
		if resp.StatusCode >= 500 {
			return nil, fmt.Errorf("%w: %w", errTransientRemote, err)
		}
		return nil, err
	}

	var gh GitHubContent
	if err := json.NewDecoder(resp.Body).Decode(&gh); err != nil {
		return nil, err
	}
	if gh.Encoding != "base64" {
		// The contents API returns no inline content for files over 1 MB (encoding "none").
		return nil, fmt.Errorf("unsupported content encoding %q for %s", gh.Encoding, configPath)
	}

	return base64.StdEncoding.DecodeString(gh.Content)
}

// rateLimitWait reports whether resp was rejected because the GitHub rate limit is exhausted,
// and how long to wait before retrying.
func rateLimitWait(resp *http.Response) (time.Duration, bool) {
	remaining := resp.Header.Get("X-RateLimit-Remaining")
	if remaining != "" {
		log.Debug("remaining github API calls: ", remaining)
	}
	if resp.StatusCode != http.StatusForbidden && resp.StatusCode != http.StatusTooManyRequests {
		return 0, false
	}
	if remaining != "0" {
		return 0, false
	}

	waitSeconds := int64(0)
	if reset, err := strconv.ParseInt(resp.Header.Get("X-RateLimit-Reset"), 10, 64); err == nil {
		if d := reset - time.Now().Unix(); d > 0 {
			waitSeconds = d
		}
	} else {
		log.Error("rateLimitReset for github API calls: ", err)
	}
	return time.Duration(waitSeconds+30) * time.Second, true
}
