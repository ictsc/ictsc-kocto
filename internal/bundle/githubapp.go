/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package bundle

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Tests replace the API URL; it is deliberately not configurable by flag.
var githubAPIURL = "https://api.github.com"

var digitsPattern = regexp.MustCompile(`^[0-9]+$`)

// Keys of the GitHub App credential Secret.
const (
	appIDKey          = "githubAppID"
	installationIDKey = "githubAppInstallationID"
	privateKeyKey     = "githubAppPrivateKey"
)

// installationToken returns a GitHub App token that can read the repository, or
// an empty token when the App is not installed on the repository.
func installationToken(ctx context.Context, dir, repository string) (string, error) {
	values := map[string]string{}
	for _, key := range []string{appIDKey, installationIDKey, privateKeyKey} {
		data, err := os.ReadFile(filepath.Join(dir, key))
		if err != nil {
			return "", fmt.Errorf("read GitHub App credential %s: %w", key, err)
		}
		values[key] = strings.TrimSpace(string(data))
		if values[key] == "" {
			return "", fmt.Errorf("GitHub App credential %s is empty", key)
		}
	}
	for _, key := range []string{appIDKey, installationIDKey} {
		if !digitsPattern.MatchString(values[key]) {
			return "", fmt.Errorf("GitHub App credential %s must contain only digits", key)
		}
	}
	jwt, err := appJWT(values[appIDKey], values[privateKeyKey])
	if err != nil {
		return "", err
	}

	u, err := url.Parse(repository)
	if err != nil {
		return "", err
	}
	fullName := strings.TrimSuffix(strings.TrimPrefix(u.Path, "/"), ".git")
	_, name, _ := strings.Cut(fullName, "/")

	status, data, detail, err := githubRequest(ctx, jwt, http.MethodGet, "/repos/"+fullName+"/installation", nil)
	if err != nil {
		return "", fmt.Errorf("check GitHub App installation for %s: %w", fullName, err)
	}
	switch status {
	case http.StatusOK:
		var installation struct {
			ID int64 `json:"id"`
		}
		if err := json.Unmarshal(data, &installation); err != nil || installation.ID <= 0 {
			return "", fmt.Errorf("GitHub App installation response for %s (%s) is invalid or has no id", fullName, detail)
		}
		if id := strconv.FormatInt(installation.ID, 10); id != values[installationIDKey] {
			return "", fmt.Errorf("GitHub App credential %s is %s, but the installation for %s is %s (%s)", installationIDKey, values[installationIDKey], fullName, id, detail)
		}
	case http.StatusNotFound:
		// A wrong App or installation ID can also give 404, so check the credentials
		// before treating the repository as public.
		status, _, installation, err := githubRequest(ctx, jwt, http.MethodGet, "/app/installations/"+values[installationIDKey], nil)
		if err != nil {
			return "", fmt.Errorf("check GitHub App credentials: %w", err)
		}
		if status != http.StatusOK {
			return "", fmt.Errorf("GitHub App credentials %s and %s do not match an installation: %s", appIDKey, installationIDKey, installation)
		}
		log.Printf("Fetching %s without authentication: the GitHub App is not installed on the repository (%s)", fullName, detail)
		return "", nil
	default:
		return "", fmt.Errorf("check GitHub App installation for %s: %s", fullName, detail)
	}

	body, err := json.Marshal(map[string]any{"repositories": []string{name}, "permissions": map[string]string{"contents": "read"}})
	if err != nil {
		return "", err
	}
	status, data, detail, err = githubRequest(ctx, jwt, http.MethodPost, "/app/installations/"+values[installationIDKey]+"/access_tokens", body)
	if err != nil {
		return "", fmt.Errorf("request GitHub App installation token for %s: %w", fullName, err)
	}
	if status != http.StatusCreated {
		return "", fmt.Errorf("issue GitHub App installation token for %s: %s", fullName, detail)
	}
	var result struct {
		Token        string `json:"token"`
		Repositories []struct {
			FullName string `json:"full_name"`
		} `json:"repositories"`
	}
	// The body can hold a token, so decode errors are not reported.
	if err := json.Unmarshal(data, &result); err != nil || result.Token == "" {
		return "", fmt.Errorf("GitHub App installation token response for %s (%s) is invalid or has no token", fullName, detail)
	}
	// The request names only the repository, so check the owner of what it covers.
	if len(result.Repositories) != 1 || !strings.EqualFold(result.Repositories[0].FullName, fullName) {
		return "", fmt.Errorf("GitHub App installation token (%s) does not cover exactly %s", detail, fullName)
	}
	return result.Token, nil
}

// githubRequest calls the GitHub API as the App. detail holds the HTTP status
// and GitHub's message for logs and errors.
func githubRequest(ctx context.Context, jwt, method, path string, body []byte) (status int, data []byte, detail string, err error) {
	request, err := http.NewRequestWithContext(ctx, method, githubAPIURL+path, bytes.NewReader(body))
	if err != nil {
		return 0, nil, "", err
	}
	request.Header.Set("Accept", "application/vnd.github+json")
	request.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	request.Header.Set("Authorization", "Bearer "+jwt)
	request.Header.Set("User-Agent", "ictsc-kocto")
	client := &http.Client{Timeout: 30 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	response, err := client.Do(request)
	if err != nil {
		return 0, nil, "", err
	}
	defer func() { _ = response.Body.Close() }()
	data, err = io.ReadAll(io.LimitReader(response.Body, 1<<20))
	if err != nil {
		return 0, nil, "", fmt.Errorf("read response (HTTP %d): %w", response.StatusCode, err)
	}

	var result struct {
		Token   string `json:"token"`
		Message string `json:"message"`
	}
	// A body that is not JSON only leaves the message empty.
	_ = json.Unmarshal(data, &result)
	detail = fmt.Sprintf("HTTP %d", response.StatusCode)
	if result.Message != "" {
		message := strings.ReplaceAll(result.Message, jwt, "[redacted]")
		if result.Token != "" {
			message = strings.ReplaceAll(message, result.Token, "[redacted]")
		}
		runes := []rune(message)
		detail += fmt.Sprintf(": %q", string(runes[:min(len(runes), 200)]))
	}
	return response.StatusCode, data, detail, nil
}

// appJWT signs the short-lived RS256 token that authenticates as the GitHub App.
func appJWT(appID, privateKey string) (string, error) {
	invalid := errors.New("GitHub App credential " + privateKeyKey + " must be a PEM encoded RSA private key")
	block, _ := pem.Decode([]byte(privateKey))
	if block == nil {
		return "", invalid
	}
	var parsed any
	var err error
	switch block.Type {
	case "RSA PRIVATE KEY":
		parsed, err = x509.ParsePKCS1PrivateKey(block.Bytes)
	case "PRIVATE KEY":
		parsed, err = x509.ParsePKCS8PrivateKey(block.Bytes)
	default:
		return "", invalid
	}
	key, ok := parsed.(*rsa.PrivateKey)
	if err != nil || !ok {
		return "", invalid
	}
	now := time.Now()
	claims, err := json.Marshal(map[string]any{"iat": now.Add(-time.Minute).Unix(), "exp": now.Add(9 * time.Minute).Unix(), "iss": appID})
	if err != nil {
		return "", err
	}
	unsigned := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"RS256","typ":"JWT"}`)) + "." + base64.RawURLEncoding.EncodeToString(claims)
	digest := sha256.Sum256([]byte(unsigned))
	signature, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, digest[:])
	if err != nil {
		return "", fmt.Errorf("sign GitHub App JWT: %w", err)
	}
	return unsigned + "." + base64.RawURLEncoding.EncodeToString(signature), nil
}
