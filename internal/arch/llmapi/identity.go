package llmapi

import (
	"context"
	"crypto"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"slices"
	"strings"
	"time"
)

// claims are what an ID token says about the user.
type claims struct {
	Issuer   string   `json:"iss"`
	Subject  string   `json:"sub"`
	Audience audience `json:"aud"`
	Expires  int64    `json:"exp"`
	Nonce    string   `json:"nonce"`
	Email    string   `json:"email"`
}

// audience is one string or a list of them.
type audience []string

func (a *audience) UnmarshalJSON(raw []byte) error {
	var one string
	if json.Unmarshal(raw, &one) == nil {
		*a = audience{one}
		return nil
	}
	return json.Unmarshal(raw, (*[]string)(a))
}

// identity checks an ID token: signed by OpenAI, for this client and this very login, not expired.
func (g *ChatGPT) identity(ctx context.Context, token, client, nonce string) (claims, error) {
	var c claims
	var head struct {
		Alg string `json:"alg"`
		Kid string `json:"kid"`
	}
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return c, errors.New("OpenAI sent no ID token")
	}
	signature, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err := errors.Join(err, segment(parts[0], &head), segment(parts[1], &c)); err != nil {
		return c, fmt.Errorf("ID token: %w", err)
	}
	switch {
	case head.Alg != "RS256":
		return c, errors.New("ID token: unexpected algorithm")
	case c.Issuer != chatGPTAuthURL || c.Subject == "" || !slices.Contains(c.Audience, client) || c.Nonce != nonce:
		return c, errors.New("ID token: made for another login")
	case time.Now().Unix() >= c.Expires:
		return c, errors.New("ID token: expired")
	}
	key, err := g.signingKey(ctx, head.Kid)
	if err != nil {
		return c, err
	}
	sum := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if rsa.VerifyPKCS1v15(key, crypto.SHA256, sum[:], signature) != nil {
		return c, errors.New("ID token: wrong signature")
	}
	return c, nil
}

func segment(part string, out any) error {
	raw, err := base64.RawURLEncoding.DecodeString(part)
	if err != nil {
		return err
	}
	return json.Unmarshal(raw, out)
}

// signingKey is OpenAI's published key with this id.
func (g *ChatGPT) signingKey(ctx context.Context, id string) (*rsa.PublicKey, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, g.auth("/.well-known/jwks.json"), nil)
	if err != nil {
		return nil, err
	}
	res, err := g.client().Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	var set struct {
		Keys []struct {
			ID       string `json:"kid"`
			Type     string `json:"kty"`
			Modulus  string `json:"n"`
			Exponent string `json:"e"`
		} `json:"keys"`
	}
	if err := json.NewDecoder(res.Body).Decode(&set); err != nil {
		return nil, fmt.Errorf("OpenAI keys: %w", err)
	}
	for _, k := range set.Keys {
		if k.ID != id || k.Type != "RSA" {
			continue
		}
		n, err1 := base64.RawURLEncoding.DecodeString(k.Modulus)
		e, err2 := base64.RawURLEncoding.DecodeString(k.Exponent)
		if err := errors.Join(err1, err2); err != nil {
			return nil, fmt.Errorf("OpenAI keys: %w", err)
		}
		return &rsa.PublicKey{N: new(big.Int).SetBytes(n), E: int(new(big.Int).SetBytes(e).Int64())}, nil
	}
	return nil, errors.New("OpenAI keys: none signed this ID token")
}
