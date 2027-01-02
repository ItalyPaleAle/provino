// Package signing authenticates the requests this service sends: webhook deliveries and calls to the authorizer
//
// Every request carries the Standard Webhooks webhook-id and webhook-timestamp headers, and then, depending on the configuration, an HMAC, Ed25519, or ML-DSA signature over its body, an OAuth2 bearer token, or nothing else
package signing

import (
	"context"
	"crypto/ed25519"
	"crypto/mldsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/italypaleale/go-kit/oauth2/clientassertion"
	"golang.org/x/oauth2"
	"golang.org/x/oauth2/clientcredentials"

	"github.com/italypaleale/provino/internal/config"
	"github.com/italypaleale/provino/webhook"
)

// Message is what an outbound request authenticates
type Message struct {
	// Stable ID of the message, which stays the same across delivery attempts so the receiver can tell a retry from a new message
	ID string
	// When this attempt was made
	Timestamp time.Time
	// Exact bytes of the request body
	Body []byte
}

// Authenticator adds credentials to an outbound request
type Authenticator interface {
	// Apply sets the headers that authenticate a request carrying msg
	Apply(ctx context.Context, req *http.Request, msg Message) error
}

// New creates the authenticator one endpoint's configuration describes
// keys holds the asymmetric signing keys and may be nil when none are configured
// timeout bounds the token requests of an OAuth2 authenticator, which use an HTTP client of their own so a slow identity provider can't consume the whole budget of the request they authenticate
func New(cfg config.ConfigOutboundAuth, keys *KeySet, timeout time.Duration) (Authenticator, error) {
	switch cfg.Type {
	case config.OutboundAuthHMAC:
		secrets := make([][]byte, 0, len(cfg.HMAC.Secrets))
		for i, secret := range cfg.HMAC.Secrets {
			key, err := webhook.DecodeSecret(secret)
			if err != nil {
				return nil, fmt.Errorf("HMAC secret %d is invalid: %w", i, err)
			}
			secrets = append(secrets, key)
		}
		return &hmacAuthenticator{secrets: secrets}, nil

	case config.OutboundAuthEd25519:
		if keys == nil || keys.ed25519 == nil {
			return nil, errors.New("no Ed25519 signing keys are configured")
		}
		return &ed25519Authenticator{key: keys.ed25519}, nil

	case config.OutboundAuthMLDSA:
		if keys == nil || keys.mldsa == nil {
			return nil, errors.New("no ML-DSA signing keys are configured")
		}
		return &mldsaAuthenticator{key: keys.mldsa}, nil

	case config.OutboundAuthOAuth2:
		source, err := newTokenSource(cfg.OAuth2, timeout)
		if err != nil {
			return nil, err
		}
		return &oauth2Authenticator{source: source}, nil

	case config.OutboundAuthNone:
		return noneAuthenticator{}, nil

	default:
		return nil, fmt.Errorf("unsupported authentication type '%s'", cfg.Type)
	}
}

// Set the Standard Webhooks headers every request carries, whatever authenticates it
func setMessageHeaders(req *http.Request, msg Message) {
	req.Header.Set(webhook.HeaderID, msg.ID)
	req.Header.Set(webhook.HeaderTimestamp, strconv.FormatInt(msg.Timestamp.Unix(), 10))
}

// hmacAuthenticator signs with every configured secret, so a receiver rotating its secret keeps verifying throughout the rotation
type hmacAuthenticator struct {
	secrets [][]byte
}

func (a *hmacAuthenticator) Apply(_ context.Context, req *http.Request, msg Message) error {
	signatures := make([]string, len(a.secrets))
	for i, secret := range a.secrets {
		signatures[i] = webhook.SignHMAC(secret, msg.ID, msg.Timestamp, msg.Body)
	}

	setMessageHeaders(req, msg)
	req.Header.Set(webhook.HeaderSignature, strings.Join(signatures, " "))
	return nil
}

// ed25519Authenticator signs with the active key of the key set
type ed25519Authenticator struct {
	key ed25519.PrivateKey
}

func (a *ed25519Authenticator) Apply(_ context.Context, req *http.Request, msg Message) error {
	setMessageHeaders(req, msg)
	req.Header.Set(webhook.HeaderSignature, webhook.SignEd25519(a.key, msg.ID, msg.Timestamp, msg.Body))
	return nil
}

// mldsaAuthenticator signs with the active ML-DSA key
type mldsaAuthenticator struct {
	key *mldsa.PrivateKey
}

func (a *mldsaAuthenticator) Apply(_ context.Context, req *http.Request, msg Message) error {
	signature, err := webhook.SignMLDSA(a.key, msg.ID, msg.Timestamp, msg.Body)
	if err != nil {
		//nolint:wrapcheck
		return err
	}

	setMessageHeaders(req, msg)
	req.Header.Set(webhook.HeaderSignature, signature)
	return nil
}

// oauth2Authenticator sends a client-credentials token, cached until it nears its expiry
type oauth2Authenticator struct {
	source oauth2.TokenSource
}

func (a *oauth2Authenticator) Apply(_ context.Context, req *http.Request, msg Message) error {
	// A token request that fails makes the request fail, which retries it rather than sending it unauthenticated
	token, err := a.source.Token()
	if err != nil {
		return fmt.Errorf("failed to obtain an access token: %w", err)
	}

	setMessageHeaders(req, msg)
	token.SetAuthHeader(req)
	return nil
}

// noneAuthenticator sends the message headers and nothing else
type noneAuthenticator struct{}

func (noneAuthenticator) Apply(_ context.Context, req *http.Request, msg Message) error {
	setMessageHeaders(req, msg)
	return nil
}

// Build the token source of an OAuth2 client-credentials grant
func newTokenSource(cfg config.ConfigOutboundOAuth2, timeout time.Duration) (oauth2.TokenSource, error) {
	params := url.Values{}
	for key, value := range cfg.EndpointParams {
		params.Set(key, value)
	}

	// Token requests travel over a client of their own, bound to a background context because the source outlives the request that first triggers it
	tokenCtx := context.WithValue(context.Background(), oauth2.HTTPClient, &http.Client{
		Timeout: timeout,
		// A redirect is answered as the response it is, which is a failure, so the client's credentials are never sent anywhere the configuration didn't name
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	})

	// A client secret is a fixed credential, so the standard grant handles it, including working out how the provider wants it sent
	if cfg.ClientSecret != "" {
		cc := &clientcredentials.Config{
			ClientID:       cfg.ClientID,
			ClientSecret:   cfg.ClientSecret,
			TokenURL:       cfg.TokenURL,
			Scopes:         cfg.Scopes,
			EndpointParams: params,
		}
		return cc.TokenSource(tokenCtx), nil
	}

	// A client assertion is obtained afresh for every token request, because the federated credential behind it is itself short-lived
	provider, err := clientassertion.NewProvider(cfg.ClientAssertion, cfg.ClientAssertionAudience)
	if err != nil {
		return nil, fmt.Errorf("failed to set up the client assertion: %w", err)
	}

	return oauth2.ReuseTokenSource(nil, &assertionTokenSource{
		ctx:      tokenCtx,
		cfg:      cfg,
		params:   params,
		provider: provider,
	}), nil
}

// assertionTokenSource requests a token authenticating with a client assertion, per RFC 7523 section 2.2
type assertionTokenSource struct {
	ctx      context.Context //nolint:containedctx // The oauth2.TokenSource interface takes no context, so the one carrying the token client is kept here
	cfg      config.ConfigOutboundOAuth2
	params   url.Values
	provider clientassertion.ProviderFn
}

func (s *assertionTokenSource) Token() (*oauth2.Token, error) {
	assertion, err := s.provider(s.ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to obtain the client assertion: %w", err)
	}

	// The assertion replaces the client secret, so it travels in the form body next to the client ID
	params := url.Values{}
	maps.Copy(params, s.params)
	params.Set("client_assertion_type", clientassertion.AssertionType)
	params.Set("client_assertion", assertion)

	cc := &clientcredentials.Config{
		ClientID:       s.cfg.ClientID,
		TokenURL:       s.cfg.TokenURL,
		Scopes:         s.cfg.Scopes,
		EndpointParams: params,
		AuthStyle:      oauth2.AuthStyleInParams,
	}
	token, err := cc.Token(s.ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to obtain an access token with a client assertion: %w", err)
	}
	return token, nil
}

// KeySet holds the active key for each algorithm and all the public keys this service publishes
type KeySet struct {
	ed25519 ed25519.PrivateKey
	mldsa   *mldsa.PrivateKey
	public  []webhook.JWK
}

// LoadKeySet reads the configured signing keys, returning nil when there are none
func LoadKeySet(cfg config.ConfigSigning) (*KeySet, error) {
	count := len(cfg.Ed25519.Keys) + len(cfg.MLDSA.Keys)
	if count == 0 {
		return nil, nil //nolint:nilnil // A nil key set means none is configured, which is a valid deployment
	}

	ks := &KeySet{public: make([]webhook.JWK, 0, count)}
	ids := make(map[string]string, count)

	// The first Ed25519 key signs, and the remaining keys are published for rotation
	for i, value := range cfg.Ed25519.Keys {
		source := fmt.Sprintf("signing.ed25519.keys entry %d", i)
		private, err := webhook.ParseEd25519PrivateKey(value)
		if err != nil {
			return nil, fmt.Errorf("%s is invalid: %w", source, err)
		}
		public, _ := private.Public().(ed25519.PublicKey)
		id := keyID(value, public)
		err = registerKeyID(ids, id, source)
		if err != nil {
			return nil, err
		}
		if i == 0 {
			ks.ed25519 = private
		}
		ks.public = append(ks.public, webhook.NewEd25519JWK(id, public))
	}

	// ML-DSA has its own active key and shares the published JWKS and key ID space
	for i, value := range cfg.MLDSA.Keys {
		source := fmt.Sprintf("signing.mldsa.keys entry %d", i)
		private, err := webhook.ParseMLDSAPrivateKey(value)
		if err != nil {
			return nil, fmt.Errorf("%s is invalid: %w", source, err)
		}

		public := private.PublicKey()
		id := keyID(value, public.Bytes())
		err = registerKeyID(ids, id, source)
		if err != nil {
			return nil, err
		}

		if i == 0 {
			ks.mldsa = private
		}

		ks.public = append(ks.public, webhook.NewMLDSAJWK(id, public))
	}

	return ks, nil
}

// Receivers that look up a key by its ID need IDs to be unique across the published set
func registerKeyID(ids map[string]string, id string, source string) error {
	other, found := ids[id]
	if found {
		return fmt.Errorf("%s and %s have the same ID '%s'", other, source, id)
	}
	ids[id] = source
	return nil
}

// Return the ID a key is published with: the `kid` of a JWK that has one, or else one derived from the public key
// The derived ID is stable for as long as the key is configured, whatever form it's written in, so receivers that cache the key set by ID keep finding it
func keyID(value string, public []byte) string {
	// The value already parsed as a key, so a JSON object here is a valid JWK
	value = strings.TrimSpace(value)
	if strings.HasPrefix(value, "{") {
		var jwk struct {
			Kid string `json:"kid"`
		}
		err := json.Unmarshal([]byte(value), &jwk)
		if err == nil && jwk.Kid != "" {
			return jwk.Kid
		}
	}

	sum := sha256.Sum256(public)
	return base64.RawURLEncoding.EncodeToString(sum[:7])
}

// JWKS returns the published key set, encoded as JSON
func (k *KeySet) JWKS() ([]byte, error) {
	data, err := json.Marshal(webhook.JWKS{Keys: k.public})
	if err != nil {
		return nil, fmt.Errorf("failed to encode the JWKS: %w", err)
	}
	return data, nil
}
