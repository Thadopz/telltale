package telemetry

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"time"

	"github.com/Thadopz/telltale/internal/authz"
	"github.com/Thadopz/telltale/internal/env/evidence/redaction"
)

const (
	LocatorAAD      = "telltale-telemetry-v1"
	LocatorLifetime = 10 * time.Minute
	LocatorKeyEnv   = "TELLTALE_TELEMETRY_KEY"
)

type Locator struct {
	Query    Query      `json:"query"`
	Kind     SourceKind `json:"kind"`
	Binding  string     `json:"binding"`
	User     string     `json:"user"`
	Tenant   string     `json:"tenant"`
	Session  string     `json:"session"`
	Expires  int64      `json:"expires"`
	TraceID  string     `json:"trace_id,omitempty"`
	Offset   int        `json:"offset,omitempty"`
	Snapshot string     `json:"snapshot,omitempty"`
}

func telemetryAEAD() (cipher.AEAD, error) {
	key, err := base64.StdEncoding.DecodeString(os.Getenv(LocatorKeyEnv))
	if err != nil || len(key) != 32 {
		return nil, fmt.Errorf("%s must contain a base64 encoded 32-byte shared secret", LocatorKeyEnv)
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

func NewAEAD() (cipher.AEAD, error) {
	return telemetryAEAD()
}

func HasLocatorKey() error {
	_, err := telemetryAEAD()
	return err
}

func SourceBinding(s SourceConfig) string {
	b, _ := json.Marshal(s)
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

func ContextSessionID(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	value, _ := ctx.Value("client_id").(string)
	return value
}

func SealLocator(ctx context.Context, s SourceConfig, loc Locator) (string, error) {
	aead, err := telemetryAEAD()
	if err != nil {
		return "", err
	}
	p := authz.PrincipalFromContext(ctx)
	loc.User = p.UserID
	loc.Tenant = p.TenantID
	loc.Session = ContextSessionID(ctx)
	loc.Binding = SourceBinding(s)
	loc.Expires = time.Now().Add(LocatorLifetime).Unix()
	b, err := json.Marshal(loc)
	if err != nil {
		return "", err
	}
	nonce := make([]byte, aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(aead.Seal(nonce, nonce, b, []byte(LocatorAAD))), nil
}

func OpenLocator(ctx context.Context, sources map[string]SourceConfig, ref string) (Locator, SourceConfig, error) {
	var loc Locator
	aead, err := telemetryAEAD()
	if err != nil {
		return loc, SourceConfig{}, err
	}
	b, err := base64.RawURLEncoding.DecodeString(ref)
	if err != nil || len(b) < aead.NonceSize() || len(b) > 16384 {
		return loc, SourceConfig{}, fmt.Errorf("invalid evidence reference")
	}
	b, err = aead.Open(nil, b[:aead.NonceSize()], b[aead.NonceSize():], []byte(LocatorAAD))
	if err != nil || json.Unmarshal(b, &loc) != nil {
		return loc, SourceConfig{}, fmt.Errorf("invalid evidence authentication")
	}
	p := authz.PrincipalFromContext(ctx)
	if loc.Expires <= time.Now().Unix() || loc.User != p.UserID || loc.Tenant != p.TenantID || loc.Session != ContextSessionID(ctx) {
		return loc, SourceConfig{}, fmt.Errorf("expired evidence or principal/session mismatch")
	}
	s, err := ResolveSource(ctx, sources, loc.Query.Source, loc.Query.Service, loc.Query.Environment, loc.Query.Instance, loc.Kind)
	if err == nil && loc.Binding != SourceBinding(s) {
		err = fmt.Errorf("evidence source configuration changed")
	}
	return loc, s, err
}

// RedactPreservingLocators redacts payload fields while preserving only valid
// authenticated locators bound to the active principal and session.
func RedactPreservingLocators(ctx context.Context, sources map[string]SourceConfig, original any) any {
	b, _ := json.Marshal(original)
	var data any
	if json.Unmarshal(b, &data) != nil {
		return redaction.RedactToolPayload(original)
	}
	redacted := redaction.RedactToolPayload(data)
	if json.Unmarshal(b, &data) != nil {
		return redacted
	}
	var restore func(any, any)
	restore = func(before, after any) {
		switch before := before.(type) {
		case map[string]any:
			after, ok := after.(map[string]any)
			if !ok {
				return
			}
			for key, value := range before {
				if slices.Contains([]string{"evidence_ref", "next_cursor", "retry_cursor"}, key) {
					if ref, ok := value.(string); ok && ref != "" {
						if _, _, err := OpenLocator(ctx, sources, ref); err == nil {
							after[key] = ref
						}
					}
					continue
				}
				restore(value, after[key])
			}
		case []any:
			after, ok := after.([]any)
			if !ok {
				return
			}
			for i := range min(len(before), len(after)) {
				restore(before[i], after[i])
			}
		}
	}
	restore(data, redacted)
	return redacted
}
