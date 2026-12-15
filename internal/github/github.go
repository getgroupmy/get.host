// Package github tells GitHub how deployments of its commits went: a commit status per application
// and commit, which GitHub shows next to the commit and in the checks of a pull request.
package github

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"
)

// DefaultAPI is GitHub's API.
const DefaultAPI = "https://api.github.com"

// SettingToken is the setting that holds the token GET.host sets commit statuses with.
const SettingToken = "github_token"

var (
	reName = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,100}$`)
	reSHA  = regexp.MustCompile(`^[0-9a-f]{40}([0-9a-f]{24})?$`)
	// git@github.com:owner/repo.git
	reSCP = regexp.MustCompile(`^[A-Za-z0-9._-]+@([A-Za-z0-9.-]+):(.+)$`)
)

// RepoOf names the GitHub repository a git URL points to, if it is one on github.com:
// https://github.com/owner/repo(.git), with or without credentials, ssh://git@github.com/owner/repo
// and git@github.com:owner/repo.git.
func RepoOf(gitURL string) (owner, repo string, ok bool) {
	gitURL = strings.TrimSpace(gitURL)
	var host, path string
	if m := reSCP.FindStringSubmatch(gitURL); m != nil && !strings.Contains(gitURL, "://") {
		host, path = m[1], m[2]
	} else {
		u, err := url.Parse(gitURL)
		if err != nil {
			return "", "", false
		}
		switch u.Scheme {
		case "https", "http", "ssh", "git":
		default:
			return "", "", false
		}
		host, path = u.Hostname(), u.Path
	}
	host = strings.ToLower(host)
	if host != "github.com" && host != "www.github.com" {
		return "", "", false
	}
	parts := strings.Split(strings.Trim(path, "/"), "/")
	if len(parts) != 2 {
		return "", "", false
	}
	owner, repo = parts[0], strings.TrimSuffix(parts[1], ".git")
	if !reName.MatchString(owner) || !reName.MatchString(repo) || repo == "." || repo == ".." {
		return "", "", false
	}
	return owner, repo, true
}

// Client talks to GitHub's API with a token.
type Client struct {
	API   string // DefaultAPI when empty
	Token string
	HTTP  *http.Client // a client with a 15 second timeout when nil
}

func (c *Client) do(ctx context.Context, method, path string, body any, out any) error {
	api := c.API
	if api == "" {
		api = DefaultAPI
	}
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(api, "/")+path, rd)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	req.Header.Set("User-Agent", "GET.host")
	req.Header.Set("Authorization", "Bearer "+c.Token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	hc := c.HTTP
	if hc == nil {
		hc = &http.Client{Timeout: 15 * time.Second}
	}
	res, err := hc.Do(req)
	if err != nil {
		return fmt.Errorf("GitHub cannot be reached: %w", err)
	}
	defer res.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if res.StatusCode/100 != 2 {
		var e struct {
			Message string `json:"message"`
		}
		json.Unmarshal(data, &e)
		switch res.StatusCode {
		case 401:
			return errors.New("GitHub does not accept the token: it is wrong, expired or revoked")
		case 403, 404:
			// GitHub answers 404 for a repository the token may not see
			return fmt.Errorf("GitHub refused (%d %s): the token needs access to this repository with permission to write commit statuses", res.StatusCode, strings.TrimSpace(e.Message))
		}
		return fmt.Errorf("GitHub answered %d %s", res.StatusCode, strings.TrimSpace(e.Message))
	}
	if out != nil {
		return json.Unmarshal(data, out)
	}
	return nil
}

// User names the account a token belongs to; it is how a token is tried before it is stored.
func (c *Client) User(ctx context.Context) (string, error) {
	var u struct {
		Login string `json:"login"`
	}
	if err := c.do(ctx, "GET", "/user", nil, &u); err != nil {
		return "", err
	}
	return u.Login, nil
}

// Status is a commit status: state is pending, success, failure or error.
type Status struct {
	State       string `json:"state"`
	TargetURL   string `json:"target_url,omitempty"`
	Description string `json:"description,omitempty"`
	Context     string `json:"context"`
}

// SetStatus sets a commit status of a commit. A newer status of the same context replaces the
// older one on GitHub's pages.
func (c *Client) SetStatus(ctx context.Context, owner, repo, sha string, st Status) error {
	if !reName.MatchString(owner) || !reName.MatchString(repo) || !reSHA.MatchString(sha) {
		return fmt.Errorf("no commit status for %s/%s@%s", owner, repo, sha)
	}
	st.Description = clip(st.Description, 140)
	st.Context = clip(st.Context, 100)
	if u, err := url.Parse(st.TargetURL); err != nil || (u.Scheme != "https" && u.Scheme != "http") {
		st.TargetURL = ""
	}
	return c.do(ctx, "POST", "/repos/"+owner+"/"+repo+"/statuses/"+sha, st, nil)
}

// clip shortens text to at most n characters.
func clip(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	r := []rune(s)
	return string(r[:n-1]) + "…"
}
