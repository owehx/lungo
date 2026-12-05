package syncer

import (
	"encoding/json"
	"testing"
)

// A Mac's Docker config names Docker Desktop's context and keychain: on a Linux machine
// every docker command failed with `context "desktop-linux": context not found`, and pulls
// with a missing docker-credential-desktop. What works there goes along.
func TestDockerConfigForLinux(t *testing.T) {
	mac := `{
	"auths": {"https://index.docker.io/v1/": {}, "ghcr.io": {"auth": "dXNlcjpwYXNz"}},
	"credsStore": "desktop",
	"credHelpers": {"gcr.io": "gcloud", "public.ecr.aws": "ecr-login", "example.io": "osxkeychain"},
	"currentContext": "desktop-linux",
	"cliPluginsExtraDirs": ["/opt/homebrew/lib/docker/cli-plugins"],
	"features": {"hooks": "true"}
}`
	var got map[string]any
	if err := json.Unmarshal(dockerConfigFor([]byte(mac)), &got); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"currentContext", "credsStore", "cliPluginsExtraDirs"} {
		if v, ok := got[k]; ok {
			t.Errorf("%s still there: %v", k, v)
		}
	}
	helpers := got["credHelpers"].(map[string]any)
	if helpers["gcr.io"] != "gcloud" || helpers["public.ecr.aws"] != "ecr-login" {
		t.Errorf("Linux helpers dropped: %v", helpers)
	}
	if _, ok := helpers["example.io"]; ok {
		t.Errorf("keychain helper kept: %v", helpers)
	}
	auths := got["auths"].(map[string]any)
	if a, _ := auths["ghcr.io"].(map[string]any); a["auth"] != "dXNlcjpwYXNz" {
		t.Errorf("a login written in the file was lost: %v", auths)
	}
	if got["features"] == nil {
		t.Error("other settings lost")
	}

	// Not JSON: left as it is.
	if string(dockerConfigFor([]byte("not json"))) != "not json" {
		t.Error("changed a file it couldn't read")
	}
}
