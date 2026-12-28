// Package operator is a client of the operator API of a control plane.
package operator

import (
	"bytes"
	"crypto/ed25519"
	cryptorand "crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/arcbjorn/a4s/operatorapi"
)

// Client signs and issues requests against a remote control plane.
//
// The client holds the operator's private key and the server holds only the
// public half, so authority always originates with a person and the server can
// verify a decision without being able to make one.
type Client struct {
	address  string
	keyID    string
	issuedBy string
	key      ed25519.PrivateKey
	http     *http.Client
}

func New(address, keyID, issuedBy string, key ed25519.PrivateKey) *Client {
	return &Client{
		address: strings.TrimSuffix(address, "/"), keyID: keyID, issuedBy: issuedBy, key: key,
		http: &http.Client{Timeout: 30 * time.Second},
	}
}

// Do signs one request and returns its body. Each call gets a fresh nonce, so a
// captured request cannot be reused even against the same endpoint.
func (c *Client) Do(method, path string, body any) ([]byte, error) {
	answer, err := c.Ask(method, path, body)
	return answer.Body, err
}

// Answer is what came back, and the nonce of the request it came back for.
type Answer struct {
	Body   []byte
	Header http.Header
	Nonce  string
}

func (c *Client) Ask(method, path string, body any) (Answer, error) {
	nonce, err := randomNonce()
	if err != nil {
		return Answer{}, err
	}
	got := Answer{Nonce: nonce}
	got.Body, got.Header, err = c.send(method, path, nonce, body)
	return got, err
}

func (c *Client) send(method, path, nonce string, body any) ([]byte, http.Header, error) {
	var payload []byte
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			return nil, nil, fmt.Errorf("encode request: %w", err)
		}
		payload = encoded
	}
	now := time.Now().UTC()
	// The signed path excludes the query string, matching what the server
	// verifies against r.URL.Path.
	signedPath := path
	if index := strings.IndexByte(signedPath, '?'); index >= 0 {
		signedPath = signedPath[:index]
	}
	signed, err := operatorapi.SignRequest(operatorapi.RequestEnvelope{
		Nonce: nonce, Method: method, Path: signedPath,
		BodyDigest: operatorapi.BodyDigest(payload), IssuedBy: c.issuedBy,
		IssuedAt: now, ExpiresAt: now.Add(2 * time.Minute),
	}, c.keyID, c.key)
	if err != nil {
		return nil, nil, err
	}
	header, err := json.Marshal(signed)
	if err != nil {
		return nil, nil, err
	}

	request, err := http.NewRequest(method, c.address+path, bytes.NewReader(payload))
	if err != nil {
		return nil, nil, err
	}
	request.Header.Set(operatorapi.SignatureHeader, string(header))
	if payload != nil {
		request.Header.Set("Content-Type", "application/json")
	}

	response, err := c.http.Do(request)
	if err != nil {
		return nil, nil, fmt.Errorf("contact server: %w", err)
	}
	defer response.Body.Close()

	// The response is bounded for the same reason the server bounds requests: a
	// hostile or broken peer must not be able to exhaust this process. One byte
	// past the limit is read so an oversized answer is reported as such, rather
	// than silently truncated into JSON that then fails to decode for a reason
	// nobody can see.
	answer, err := io.ReadAll(io.LimitReader(response.Body, operatorapi.MaxRequestBody+1))
	if err != nil {
		return nil, nil, fmt.Errorf("read response: %w", err)
	}
	if len(answer) > operatorapi.MaxRequestBody {
		return nil, nil, fmt.Errorf("server response to %s %s exceeds %d bytes", method, path, operatorapi.MaxRequestBody)
	}
	if response.StatusCode >= 400 {
		return nil, nil, fmt.Errorf("server refused %s %s: %s: %s",
			method, path, response.Status, strings.TrimSpace(string(answer)))
	}
	return answer, response.Header, nil
}

func randomNonce() (string, error) {
	raw := make([]byte, 16)
	if _, err := cryptorand.Read(raw); err != nil {
		return "", fmt.Errorf("generate nonce: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(raw), nil
}
