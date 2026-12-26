package release

import (
	"bytes"
	"crypto/ed25519"
	"encoding/json"
	"strings"
	"testing"
)

const sum = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"

func example() Manifest {
	return Manifest{
		APIVersion: APIVersion, Version: "v0.3.0", Commit: strings.Repeat("ab", 20), Date: "2026-01-02T03:04:05Z",
		Parts: []Part{
			{Name: "runc", Version: "v1.6.1", OS: "linux", Arch: "amd64", URL: "https://example.com/runc", SHA256: sum, Size: 7,
				Files: map[string]string{".": "bin/runc"}},
			{Name: "a4s", Version: "v0.3.0", OS: "linux", Arch: "amd64", URL: "https://example.com/a4s", SHA256: sum, Size: 7,
				Files: map[string]string{".": "bin/a4s"}},
			{Name: "a4s", Version: "v0.3.0", OS: "linux", Arch: "arm64", URL: "https://example.com/a4s-arm64", SHA256: sum, Size: 7,
				Files: map[string]string{".": "bin/a4s"}},
			{Name: "a4s-convert", Version: "v0.3.0", OS: "linux", Arch: "amd64", URL: "https://example.com/c", SHA256: sum, Size: 7},
		},
	}
}

func encode(t *testing.T, manifest Manifest) []byte {
	t.Helper()
	raw, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func pair(t *testing.T, seed byte) (ed25519.PublicKey, ed25519.PrivateKey) {
	t.Helper()
	key := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{seed}, ed25519.SeedSize))
	return key.Public().(ed25519.PublicKey), key
}

func TestOnlyASignedManifestOpens(t *testing.T) {
	public, private := pair(t, 1)
	_, stranger := pair(t, 2)
	keys := Keys{"release-1": public}
	manifest := encode(t, example())

	good, err := Sign(manifest, "release-1", private)
	if err != nil {
		t.Fatal(err)
	}
	sealed, err := Seal(manifest, []Signature{{KeyID: "release-9", Sig: []byte("x")}, good}, keys)
	if err != nil {
		t.Fatal(err)
	}
	opened, err := Open(sealed, keys)
	if err != nil {
		t.Fatal(err)
	}
	if opened.Version != "v0.3.0" || len(opened.For("linux", "amd64")) != 2 {
		t.Fatalf("opened %+v", opened)
	}

	forged, err := Sign(manifest, "release-1", stranger)
	if err != nil {
		t.Fatal(err)
	}
	var envelope Envelope
	if err := json.Unmarshal(sealed, &envelope); err != nil {
		t.Fatal(err)
	}
	for name, change := range map[string]func(*Envelope){
		"another manifest":       func(e *Envelope) { e.Payload = bytes.Replace(e.Payload, []byte("v0.3.0"), []byte("v0.3.1"), 1) },
		"no signature":           func(e *Envelope) { e.Signatures = nil },
		"a stranger's signature": func(e *Envelope) { e.Signatures = []Signature{forged} },
		"an unknown name":        func(e *Envelope) { e.Signatures = []Signature{{KeyID: "release-2", Sig: good.Sig}} },
		"another type":           func(e *Envelope) { e.PayloadType = "application/json" },
		"the bare payload signed": func(e *Envelope) {
			e.Signatures = []Signature{{KeyID: "release-1", Sig: ed25519.Sign(private, e.Payload)}}
		},
	} {
		changed := envelope
		change(&changed)
		raw, err := json.Marshal(changed)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := Open(raw, keys); err == nil {
			t.Errorf("%s: it opened", name)
		}
	}
	if _, err := Open(sealed, nil); err == nil {
		t.Error("it opened without a key")
	}
}

func TestManifestIsRefused(t *testing.T) {
	if _, err := ParseManifest(encode(t, example())); err != nil {
		t.Fatal(err)
	}
	for name, change := range map[string]func(*Manifest){
		"another form":            func(m *Manifest) { m.APIVersion = "a4s.io/release/v2" },
		"no version":              func(m *Manifest) { m.Version = "latest" },
		"no commit":               func(m *Manifest) { m.Commit = "abc" },
		"no date":                 func(m *Manifest) { m.Date = "today" },
		"no parts":                func(m *Manifest) { m.Parts = nil },
		"reached from later only": func(m *Manifest) { m.From = "v0.4.0" },
		"a part twice":            func(m *Manifest) { m.Parts = append(m.Parts, m.Parts[0]) },
		"plain http":              func(m *Manifest) { m.Parts[0].URL = "http://example.com/runc" },
		"a password in the URL":   func(m *Manifest) { m.Parts[0].URL = "https://a:b@example.com/runc" },
		"no checksum":             func(m *Manifest) { m.Parts[0].SHA256 = "" },
		"no size":                 func(m *Manifest) { m.Parts[0].Size = 0 },
		"out of the directory":    func(m *Manifest) { m.Parts[0].Files = map[string]string{".": "../etc/passwd"} },
		"an absolute target":      func(m *Manifest) { m.Parts[0].Files = map[string]string{".": "/bin/sh"} },
		"another directory":       func(m *Manifest) { m.Parts[0].Files = map[string]string{".": "etc/x"} },
		"up in the archive":       func(m *Manifest) { m.Parts[0].Files = map[string]string{"../x": "bin/x"} },
		"two files in one place":  func(m *Manifest) { m.Parts[0].Files = map[string]string{"a": "bin/x", "b": "bin/x"} },
	} {
		manifest := example()
		change(&manifest)
		if _, err := ParseManifest(encode(t, manifest)); err == nil {
			t.Errorf("%s: it was taken", name)
		}
	}
	// What a later a4s adds must not keep this one from updating to it.
	extended := bytes.Replace(encode(t, example()), []byte(`{"api_version"`), []byte(`{"added_later":1,"api_version"`), 1)
	if _, err := ParseManifest(extended); err != nil {
		t.Errorf("a field that is not known: %v", err)
	}
}

func TestVersionsAreInOrder(t *testing.T) {
	order := []string{"v0.2.0-dev", "v0.2.0", "v0.2.1", "v0.3.0-rc.1", "v0.3.0-rc.2", "v0.3.0-rc.10", "v0.3.0", "v0.10.0", "v1.0.0"}
	for i, a := range order {
		for j, b := range order {
			x, err := ParseVersion(a)
			if err != nil {
				t.Fatal(err)
			}
			y, err := ParseVersion(strings.TrimPrefix(b, "v"))
			if err != nil {
				t.Fatal(err)
			}
			if got := x.Compare(y); (got < 0) != (i < j) || (got > 0) != (i > j) {
				t.Errorf("%s against %s: %d", a, b, got)
			}
		}
		if version, _ := ParseVersion(a); version.String() != a {
			t.Errorf("%s became %s", a, version)
		}
	}
	for _, bad := range []string{"", "v1", "1.2", "v1.2.3.4", "v01.2.3", "latest", "v1.2.x"} {
		if _, err := ParseVersion(bad); err == nil {
			t.Errorf("%q is a version", bad)
		}
	}
}

func TestStepsBetweenVersions(t *testing.T) {
	for _, test := range []struct {
		running, to, from string
		allowed           bool
	}{
		{"v0.2.0-dev", "v0.2.0", "", true},
		{"v0.2.0", "v0.2.1", "", true},
		{"v0.2.0", "v0.3.0", "", true},
		{"v0.2.0", "v0.2.0", "", false},
		{"v0.3.0", "v0.2.9", "", false},
		{"v0.3.0", "v0.3.0-rc.1", "", false},
		{"v0.2.0", "v0.4.0", "", false},
		{"v0.9.0", "v1.0.0", "", false},
		{"v0.9.0", "v1.0.0", "v0.9.0", true},
		{"v0.8.0", "v1.0.0", "v0.9.0", false},
		{"v0.2.0-dev", "v0.3.0", "v0.2.0", true},
	} {
		running, err := ParseVersion(test.running)
		if err != nil {
			t.Fatal(err)
		}
		err = Manifest{Version: test.to, From: test.from}.CheckStep(running)
		if (err == nil) != test.allowed {
			t.Errorf("%s to %s (from %q): %v", test.running, test.to, test.from, err)
		}
	}
}

func TestSignaturesInATagMessage(t *testing.T) {
	_, private := pair(t, 1)
	signature, err := Sign(encode(t, example()), "release-1", private)
	if err != nil {
		t.Fatal(err)
	}
	found, err := ParseSignatures("a4s v0.3.0\n\nWhat is new.\n\n" + FormatSignatures([]Signature{signature}) + "\nmore")
	if err != nil {
		t.Fatal(err)
	}
	if len(found) != 1 || found[0].KeyID != "release-1" || !bytes.Equal(found[0].Sig, signature.Sig) {
		t.Fatalf("found %+v", found)
	}
	for _, bad := range []string{"", blockBegin + "\n", blockBegin + "\nrelease-1\n" + blockEnd, blockBegin + "\nrelease-1 !!\n" + blockEnd} {
		if _, err := ParseSignatures(bad); err == nil {
			t.Errorf("%q has a signature", bad)
		}
	}
}

func TestBuiltInKeysAreThere(t *testing.T) {
	keys, err := BuiltInKeys()
	if err != nil {
		t.Fatal(err)
	}
	if len(keys) < 2 {
		t.Fatalf("there are %d release keys; without a second one, a lost key ends all updates", len(keys))
	}
}
