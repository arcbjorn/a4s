package operatorapi

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Client reads the view of a control plane. A reader key is enough for it, and all that a
// program should get which only shows something.
type Client struct {
	// Address is that of the metrics of the control plane or of its operator API, such as
	// http://127.0.0.1:7481.
	Address string
	// KeyID is the name that the control plane knows the key under, and Name who asks, for
	// its log. Without a Name it is the KeyID.
	KeyID, Name string
	Key         ed25519.PrivateKey
	// HTTP makes the requests. Without one, a request may take 10 seconds.
	HTTP *http.Client
}

var defaultHTTP = &http.Client{Timeout: 10 * time.Second}

// Overview returns the control plane and all of its goals.
func (c *Client) Overview(ctx context.Context) (Overview, error) {
	var overview Overview
	return overview, c.read(ctx, "/v1/view", &overview)
}

// Goal returns one goal with its history.
func (c *Client) Goal(ctx context.Context, id string) (Detail, error) {
	var detail Detail
	return detail, c.read(ctx, "/v1/view/"+url.PathEscape(id), &detail)
}

// StatusError is an answer other than 200.
type StatusError struct {
	Code    int
	Message string
}

func (e *StatusError) Error() string {
	return fmt.Sprintf("the control plane answered %d: %s", e.Code, e.Message)
}

// maxAnswer bounds what a broken peer can make this process hold.
const maxAnswer = 16 << 20

func (c *Client) read(ctx context.Context, path string, into any) error {
	nonce := make([]byte, 16)
	if _, err := rand.Read(nonce); err != nil {
		return fmt.Errorf("generate nonce: %w", err)
	}
	name := c.Name
	if name == "" {
		name = c.KeyID
	}
	// The path is signed as the server sees it: without the escapes.
	signedPath, err := url.PathUnescape(path)
	if err != nil {
		return err
	}
	now := time.Now().UTC()
	signed, err := SignRequest(RequestEnvelope{
		Nonce: base64.RawURLEncoding.EncodeToString(nonce), Method: http.MethodGet, Path: signedPath,
		IssuedBy: name, IssuedAt: now, ExpiresAt: now.Add(time.Minute),
	}, c.KeyID, c.Key)
	if err != nil {
		return err
	}
	header, err := json.Marshal(signed)
	if err != nil {
		return err
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimSuffix(c.Address, "/")+path, nil)
	if err != nil {
		return err
	}
	request.Header.Set(SignatureHeader, string(header))
	client := c.HTTP
	if client == nil {
		client = defaultHTTP
	}
	response, err := client.Do(request)
	if err != nil {
		return fmt.Errorf("ask the control plane: %w", err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		said, _ := io.ReadAll(io.LimitReader(response.Body, 1<<10))
		return &StatusError{Code: response.StatusCode, Message: strings.TrimSpace(string(said))}
	}
	answer, err := io.ReadAll(io.LimitReader(response.Body, maxAnswer+1))
	if err != nil {
		return fmt.Errorf("read the answer: %w", err)
	}
	if len(answer) > maxAnswer {
		return fmt.Errorf("the answer is larger than %d bytes", maxAnswer)
	}
	if err := json.Unmarshal(answer, into); err != nil {
		return fmt.Errorf("decode the answer: %w", err)
	}
	return nil
}

// ParseKey reads a private key as `a4s keygen` writes it: base64 on one line.
func ParseKey(text []byte) (ed25519.PrivateKey, error) {
	// With or without the padding, as every other part of a4s takes a key.
	raw, err := base64.RawStdEncoding.DecodeString(strings.TrimRight(strings.TrimSpace(string(text)), "="))
	if err != nil || len(raw) != ed25519.PrivateKeySize {
		return nil, fmt.Errorf("this is not a private key of a4s keygen")
	}
	// The public half follows the seed. If they disagree, no signature would ever be accepted.
	if key := ed25519.NewKeyFromSeed(raw[:ed25519.SeedSize]); !bytes.Equal(key, raw) {
		return nil, fmt.Errorf("the private key is damaged")
	}
	return ed25519.PrivateKey(raw), nil
}
