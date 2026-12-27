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
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

const testToken = "ghs_test-installation-token"

func testKey(t *testing.T) *rsa.PrivateKey {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	return key
}

func credentialsDir(t *testing.T, values map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for name, value := range values {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(value), 0600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func validCredentials(key *rsa.PrivateKey) map[string]string {
	data := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})
	return map[string]string{appIDKey: " 123\n", installationIDKey: "456\n", privateKeyKey: string(data)}
}

func fakeGitHub(t *testing.T, handler http.HandlerFunc) {
	t.Helper()
	server := httptest.NewServer(handler)
	previous := githubAPIURL
	githubAPIURL = server.URL
	t.Cleanup(func() {
		githubAPIURL = previous
		server.Close()
	})
}

func respond(status int, body string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}
}

func tokenResponse(fullName string) string {
	return `{"token":"` + testToken + `","repositories":[{"full_name":"` + fullName + `"}]}`
}

const installationResponse = `{"id":456}`

// fakeApp answers the installation lookup (GET) and the token request (POST).
// The configured installation 456 exists.
func fakeApp(t *testing.T, installation, token http.HandlerFunc) {
	t.Helper()
	fakeGitHub(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/app/installations/456" {
			respond(http.StatusOK, installationResponse)(w, r)
			return
		}
		if r.Method == http.MethodGet {
			installation(w, r)
			return
		}
		token(w, r)
	})
}

func checkJWT(t *testing.T, key *rsa.PrivateKey, authorization string, before, after time.Time) {
	t.Helper()
	jwt, ok := strings.CutPrefix(authorization, "Bearer ")
	parts := strings.Split(jwt, ".")
	if !ok || len(parts) != 3 {
		t.Fatal("request has no bearer JWT")
	}
	decoded := make([][]byte, len(parts))
	for i, part := range parts {
		data, err := base64.RawURLEncoding.DecodeString(part)
		if err != nil {
			t.Fatal(err)
		}
		decoded[i] = data
	}
	digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if err := rsa.VerifyPKCS1v15(&key.PublicKey, crypto.SHA256, digest[:], decoded[2]); err != nil {
		t.Fatal(err)
	}
	var header struct {
		Alg string `json:"alg"`
	}
	var claims struct {
		Iat int64  `json:"iat"`
		Exp int64  `json:"exp"`
		Iss string `json:"iss"`
	}
	if err := json.Unmarshal(decoded[0], &header); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(decoded[1], &claims); err != nil {
		t.Fatal(err)
	}
	if header.Alg != "RS256" || claims.Iss != "123" || claims.Exp-claims.Iat != 600 ||
		claims.Iat < before.Unix()-60 || claims.Iat > after.Unix()-60 {
		t.Fatalf("unexpected JWT: %+v %+v", header, claims)
	}
}

func TestInstallationTokenRequest(t *testing.T) {
	key := testKey(t)
	pkcs8, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	for _, block := range []*pem.Block{
		{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)},
		{Type: "PRIVATE KEY", Bytes: pkcs8},
	} {
		t.Run(block.Type, func(t *testing.T) {
			var lookup, request *http.Request
			var body []byte
			fakeApp(t, func(w http.ResponseWriter, r *http.Request) {
				lookup = r.Clone(context.Background())
				respond(http.StatusOK, installationResponse)(w, r)
			}, func(w http.ResponseWriter, r *http.Request) {
				request = r.Clone(context.Background())
				body, _ = io.ReadAll(r.Body)
				respond(http.StatusCreated, tokenResponse("ICTSC/Labs"))(w, r)
			})
			values := validCredentials(key)
			values[privateKeyKey] = "\n" + string(pem.EncodeToMemory(block)) + "\n"
			before := time.Now()
			token, err := installationToken(context.Background(), credentialsDir(t, values), "https://github.com/ictsc/labs.git")
			after := time.Now()
			if err != nil || token != testToken {
				t.Fatalf("unexpected result: token matched %t, error %v", token == testToken, err)
			}
			if request.Method != http.MethodPost || request.URL.Path != "/app/installations/456/access_tokens" {
				t.Fatalf("unexpected request: %s %s", request.Method, request.URL.Path)
			}
			if lookup.Method != http.MethodGet || lookup.URL.Path != "/repos/ictsc/labs/installation" {
				t.Fatalf("unexpected request: %s %s", lookup.Method, lookup.URL.Path)
			}
			for name, want := range map[string]string{
				"Accept":               "application/vnd.github+json",
				"X-GitHub-Api-Version": "2022-11-28",
				"User-Agent":           "ictsc-kocto",
			} {
				for _, r := range []*http.Request{lookup, request} {
					if got := r.Header.Get(name); got != want {
						t.Errorf("%s %s: got %q, want %q", r.Method, name, got, want)
					}
				}
			}
			checkJWT(t, key, lookup.Header.Get("Authorization"), before, after)
			var got, want any
			if err := json.Unmarshal(body, &got); err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal([]byte(`{"repositories":["labs"],"permissions":{"contents":"read"}}`), &want); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("unexpected body: %s", body)
			}
			checkJWT(t, key, request.Header.Get("Authorization"), before, after)
		})
	}
}

func TestInstallationTokenResponses(t *testing.T) {
	dir := credentialsDir(t, validCredentials(testKey(t)))
	installed := respond(http.StatusOK, installationResponse)
	issued := respond(http.StatusCreated, tokenResponse("ictsc/labs"))
	redirect := func(status int) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/moved" {
				t.Error("redirect followed")
			}
			w.Header().Set("Location", "/moved")
			w.WriteHeader(status)
		}
	}
	echo := func(status int) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			respond(status, `{"message":"`+r.Header.Get("Authorization")+`"}`)(w, r)
		}
	}
	for _, test := range []struct {
		name         string
		installation http.HandlerFunc
		token        http.HandlerFunc // nil when no token must be requested
		wantError    string
		fallback     bool
	}{
		{name: "not installed", installation: respond(http.StatusNotFound, `{"message":"Not Found"}`), fallback: true},
		{name: "other installation", installation: respond(http.StatusOK, `{"id":789}`), wantError: "githubAppInstallationID is 456, but the installation for ictsc/labs is 789"},
		{name: "no installation id", installation: respond(http.StatusOK, `{}`), wantError: "HTTP 200"},
		{name: "moved", installation: redirect(http.StatusMovedPermanently), wantError: "HTTP 301"},
		{name: "unauthorized", installation: respond(http.StatusUnauthorized, `{"message":"Bad credentials"}`), wantError: `HTTP 401: "Bad credentials"`},
		{name: "forbidden", installation: respond(http.StatusForbidden, `{"message":"`+strings.Repeat("x", 201)+`"}`), wantError: `HTTP 403: "` + strings.Repeat("x", 200) + `"`},
		{name: "server error", installation: respond(http.StatusBadGateway, "not JSON"), wantError: "HTTP 502"},
		{name: "echoed JWT", installation: echo(http.StatusInternalServerError), wantError: `HTTP 500: "Bearer [redacted]"`},
		{name: "token rejected", installation: installed, token: respond(http.StatusUnprocessableEntity, `{"message":"not accessible"}`), wantError: `HTTP 422: "not accessible"`},
		{name: "token not found", installation: installed, token: respond(http.StatusNotFound, `{"message":"Not Found"}`), wantError: "HTTP 404"},
		{name: "token redirect", installation: installed, token: redirect(http.StatusTemporaryRedirect), wantError: "HTTP 307"},
		{name: "unexpected success", installation: installed, token: respond(http.StatusOK, tokenResponse("ictsc/labs")), wantError: "HTTP 200"},
		{name: "no token", installation: installed, token: respond(http.StatusCreated, `{}`), wantError: "HTTP 201"},
		{name: "other owner", installation: installed, token: respond(http.StatusCreated, tokenResponse("other/labs")), wantError: "HTTP 201"},
		{name: "no repositories", installation: installed, token: respond(http.StatusCreated, `{"token":"`+testToken+`","repositories":[]}`), wantError: "HTTP 201"},
		{name: "two repositories", installation: installed, token: respond(http.StatusCreated, `{"token":"`+testToken+`","repositories":[{"full_name":"ictsc/labs"},{"full_name":"ictsc/other"}]}`), wantError: "HTTP 201"},
	} {
		t.Run(test.name, func(t *testing.T) {
			fakeApp(t, test.installation, func(w http.ResponseWriter, r *http.Request) {
				if test.token == nil {
					t.Error("token requested")
					issued(w, r)
					return
				}
				test.token(w, r)
			})
			var logs bytes.Buffer
			log.SetOutput(&logs)
			t.Cleanup(func() { log.SetOutput(os.Stderr) })
			token, err := installationToken(context.Background(), dir, "https://github.com/ictsc/labs")
			if token != "" {
				t.Fatal("token used")
			}
			if test.wantError == "" && err != nil || test.wantError != "" && (err == nil || !strings.Contains(err.Error(), test.wantError)) {
				t.Fatalf("unexpected error: %v", err)
			}
			if test.fallback != strings.Contains(logs.String(), "Fetching ictsc/labs without authentication") {
				t.Fatalf("unexpected log: %s", logs.String())
			}
			output := logs.String()
			if err != nil {
				output += err.Error()
			}
			for _, secret := range []string{testToken, "eyJ", "PRIVATE KEY-----"} {
				if strings.Contains(output, secret) {
					t.Fatalf("secret in output: %s", output)
				}
			}
		})
	}
}

func TestInstallationTokenRejectsUnknownInstallation(t *testing.T) {
	for _, status := range []int{http.StatusUnauthorized, http.StatusNotFound, http.StatusBadGateway} {
		var paths []string
		fakeGitHub(t, func(w http.ResponseWriter, r *http.Request) {
			paths = append(paths, r.Method+" "+r.URL.Path)
			if len(paths) == 1 {
				respond(http.StatusNotFound, `{"message":"Not Found"}`)(w, r)
				return
			}
			respond(status, `{"message":"rejected"}`)(w, r)
		})
		token, err := installationToken(context.Background(), credentialsDir(t, validCredentials(testKey(t))), "https://github.com/ictsc/labs")
		if token != "" || err == nil || !strings.Contains(err.Error(), fmt.Sprintf("do not match an installation: HTTP %d", status)) {
			t.Fatalf("unexpected error: %v", err)
		}
		if want := []string{"GET /repos/ictsc/labs/installation", "GET /app/installations/456"}; !reflect.DeepEqual(paths, want) {
			t.Fatalf("unexpected requests: %q", paths)
		}
	}
}

func TestInstallationTokenConnectionError(t *testing.T) {
	server := httptest.NewServer(http.NotFoundHandler())
	server.Close()
	previous := githubAPIURL
	githubAPIURL = server.URL
	t.Cleanup(func() { githubAPIURL = previous })
	token, err := installationToken(context.Background(), credentialsDir(t, validCredentials(testKey(t))), "https://github.com/ictsc/labs")
	if token != "" || err == nil || !strings.Contains(err.Error(), "check GitHub App installation for ictsc/labs") || strings.Contains(err.Error(), "eyJ") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestInstallationTokenCredentials(t *testing.T) {
	key := testKey(t)
	fakeGitHub(t, func(http.ResponseWriter, *http.Request) { t.Error("request sent with invalid credentials") })
	for _, name := range []string{appIDKey, installationIDKey, privateKeyKey} {
		for _, test := range []struct{ kind, value string }{{kind: "missing"}, {"empty", " \n"}, {"invalid", "secret-value"}} {
			t.Run(name+" "+test.kind, func(t *testing.T) {
				values := validCredentials(key)
				if test.kind == "missing" {
					delete(values, name)
				} else {
					values[name] = test.value
				}
				_, err := installationToken(context.Background(), credentialsDir(t, values), "https://github.com/ictsc/labs")
				if err == nil || !strings.Contains(err.Error(), name) || strings.Contains(err.Error(), "secret-value") {
					t.Fatalf("unexpected error: %v", err)
				}
			})
		}
	}
}

func TestBuildGivesTokenOnlyToGitFetch(t *testing.T) {
	root := t.TempDir()
	tools, disk, record := filepath.Join(root, "tools"), filepath.Join(root, "disk"), filepath.Join(root, "record")
	for _, dir := range []string{tools, disk} {
		if err := os.Mkdir(dir, 0755); err != nil {
			t.Fatal(err)
		}
	}
	// Every fake tool records its arguments and Git configuration environment,
	// one line per call in two separate files. Git also records the names of all
	// its variables: inherited ones could print the token or change the repository.
	const prefix = `#!/bin/sh
printf '%s %s\n' "${0##*/}" "$*" >> "$BUNDLE_TEST_RECORD.args"
[ "${0##*/}" != git ] || names=$(env | sed -n 's/^\(GIT_[^=]*\)=.*/\1/p' | sort | tr '\n' ' ')
printf '%s|%s|%s|%s\n' "$GIT_CONFIG_COUNT" "$GIT_CONFIG_KEY_0" "$GIT_CONFIG_VALUE_0" "$names" >> "$BUNDLE_TEST_RECORD.env"
`
	for name, script := range map[string]string{
		"git": `case " $* " in
 *" rev-parse "*) echo "$BUNDLE_TEST_COMMIT" ;;
 *" checkout "*) printf 'topology:\n  nodes:\n    n1: {image: alpine}\n' > topology.clab.yml ;;
esac
`,
		"qemu-img": `if [ "$1" = info ]; then
 echo '{"virtual-size":4096}'
else
 for last; do :; done
 printf raw > "$last"
fi
`,
		"build-bundle.sh": "printf qcow > \"$2\"\n",
	} {
		if err := os.WriteFile(filepath.Join(tools, name), []byte(prefix+script), 0755); err != nil {
			t.Fatal(err)
		}
	}
	source := validSource()
	t.Setenv("PATH", tools+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("BUNDLE_TEST_RECORD", record)
	t.Setenv("BUNDLE_TEST_COMMIT", source.CommitHash)
	for _, name := range []string{"GIT_CONFIG_COUNT", "GIT_CONFIG_KEY_0", "GIT_CONFIG_VALUE_0"} {
		t.Setenv(name, "")
	}
	t.Setenv("GIT_TRACE2_ENV_VARS", "GIT_CONFIG_VALUE_0")
	t.Setenv("GIT_INDEX_FILE", "other")
	fakeApp(t, respond(http.StatusOK, installationResponse), respond(http.StatusCreated, tokenResponse("ictsc/labs")))

	dir := credentialsDir(t, validCredentials(testKey(t)))
	if err := Build(context.Background(), source, nil, disk, filepath.Join(tools, "build-bundle.sh"), dir); err != nil {
		t.Fatal(err)
	}
	readLines := func(name string) []string {
		data, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		return strings.Split(strings.TrimSuffix(string(data), "\n"), "\n")
	}
	args, environments := readLines(record+".args"), readLines(record+".env")
	// init, fetch, rev-parse, checkout, ls-files, script and two qemu-img calls.
	if len(args) != 8 || len(environments) != len(args) {
		t.Fatalf("unexpected commands: %q %q", args, environments)
	}
	basic := base64.StdEncoding.EncodeToString([]byte("x-access-token:" + testToken))
	fetches := 0
	for i, line := range args {
		if strings.Contains(line, testToken) || strings.Contains(line, basic) {
			t.Errorf("token in arguments of command %d", i)
		}
		want := "|||"
		if strings.HasPrefix(line, "git ") {
			want += "GIT_CONFIG_GLOBAL GIT_CONFIG_NOSYSTEM GIT_TERMINAL_PROMPT "
		}
		if strings.Contains(line, " fetch ") {
			fetches++
			want = "1|http.https://github.com/.extraheader|Authorization: Basic " + basic +
				"|GIT_CONFIG_COUNT GIT_CONFIG_GLOBAL GIT_CONFIG_KEY_0 GIT_CONFIG_NOSYSTEM GIT_CONFIG_VALUE_0 GIT_TERMINAL_PROMPT "
		}
		if environments[i] != want {
			t.Errorf("unexpected environment of %s: %s", line, environments[i])
		}
	}
	if fetches != 1 {
		t.Fatalf("unexpected commands: %q", args)
	}
	if os.Getenv("GIT_CONFIG_VALUE_0") != "" {
		t.Fatal("token set in the builder environment")
	}
}
