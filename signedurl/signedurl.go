// SPDX-License-Identifier: Apache-2.0
// Copyright (c) 2026 Lanka Software Foundation

// Package signedurl signs a request a server hands to one user as a link, and
// verifies that link when the user sends it back.
//
// A link authorizes one method on one path with a fixed set of query
// parameters, for one subject, until it expires. Anything else, such as
// another path, an added parameter, a later expiry or a different user, fails
// verification. The subject is signed but never written into the link: the
// verifying server reads it from the caller's own authentication, so a link
// that leaks is useless to anyone else.
//
// Links are signed with Ed25519. A Keyset holds one private key per key ID
// (kid): the active one signs new links, and every one verifies the links that
// name it, so keys can be rotated without breaking links already handed out.
//
// The package only signs and verifies. It does not choose what a link may
// point at, read configuration, map errors to HTTP statuses or audit: callers
// do.
package signedurl

import (
	"crypto/ed25519"
	"encoding/base64"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Query parameters every link carries. A Request's own query may not use
// these names.
const (
	// ParamExpires is the Unix time, in seconds, from which the link is no
	// longer accepted.
	ParamExpires = "exp"
	// ParamKeyID names the key the link was signed with. It is not signed: it
	// only selects the key that checks the signature.
	ParamKeyID = "kid"
	// ParamSignature is the Ed25519 signature, in unpadded base64url.
	ParamSignature = "sig"
)

var (
	// ErrInvalid means the link was not signed by this Signer for this
	// request and subject, or has been altered. Callers should not tell the
	// client which check failed.
	ErrInvalid = errors.New("signedurl: invalid link")
	// ErrExpired means the link is intact and was signed for this subject,
	// but its expiry has passed.
	ErrExpired = errors.New("signedurl: link expired")
)

// separator joins the signed parts. No part can contain it: the path and
// query are percent-encoded, the method is checked, exp is digits, and the
// purpose and subject are refused if they hold it.
const separator = "\x00"

// kidPattern keeps key IDs short and safe to put in a URL unescaped.
var kidPattern = regexp.MustCompile(`^[a-z0-9_-]{1,32}$`)

// methodPattern accepts upper-case HTTP method names such as POST.
var methodPattern = regexp.MustCompile(`^[A-Z]{1,16}$`)

var encoding = base64.RawURLEncoding

// Request is what a link authorizes.
type Request struct {
	// Method is the upper-case HTTP method the link must be sent with.
	Method string
	// Path is the URL path in its escaped form, exactly as the server will
	// read it back from the request, such as /api/v1/reports/RPT-42/export.
	// Each value filled into it must already be escaped with url.PathEscape.
	Path string
	// Query holds parameters that are signed and travel in the link.
	Query url.Values
	// Subject is who may use the link, such as the ID of the authenticated
	// user it is issued to. It is signed but never put in the link.
	Subject string
}

// Keyset holds the keys links are signed and verified with.
type Keyset struct {
	activeKID string
	private   ed25519.PrivateKey
	public    map[string]ed25519.PublicKey
}

// ParseSeed decodes a private key from its 32-byte seed in standard base64,
// such as the output of `openssl rand -base64 32`. The error never contains
// the value.
func ParseSeed(encoded string) (ed25519.PrivateKey, error) {
	seed, err := base64.StdEncoding.DecodeString(strings.TrimSpace(encoded))
	if err != nil {
		return nil, errors.New("signedurl: key seed is not valid standard base64")
	}
	if len(seed) != ed25519.SeedSize {
		return nil, fmt.Errorf("signedurl: key seed is %d bytes, want %d", len(seed), ed25519.SeedSize)
	}
	return ed25519.NewKeyFromSeed(seed), nil
}

// NewKeyset returns a Keyset that signs with the key named activeKID and
// verifies with every key in keys. Only private keys are given: each public
// key is derived from its private key.
//
// To rotate without failing links on servers that have not yet been updated,
// first add the new key to every server, then make it active. Keep a retired
// key until every link it signed has expired.
func NewKeyset(activeKID string, keys map[string]ed25519.PrivateKey) (*Keyset, error) {
	if len(keys) == 0 {
		return nil, errors.New("signedurl: keyset has no keys")
	}
	ks := &Keyset{activeKID: activeKID, public: make(map[string]ed25519.PublicKey, len(keys))}
	for kid, key := range keys {
		if !kidPattern.MatchString(kid) {
			return nil, fmt.Errorf("signedurl: key ID %q must match %s", kid, kidPattern)
		}
		if len(key) != ed25519.PrivateKeySize {
			return nil, fmt.Errorf("signedurl: key %q is %d bytes, want %d", kid, len(key), ed25519.PrivateKeySize)
		}
		ks.public[kid] = key.Public().(ed25519.PublicKey)
	}
	active, ok := keys[activeKID]
	if !ok {
		return nil, fmt.Errorf("signedurl: active key ID %q is not in the keyset", activeKID)
	}
	// Copied, so a caller that reuses its slice cannot change the key in use.
	ks.private = append(ed25519.PrivateKey(nil), active...)
	return ks, nil
}

// Signer signs and verifies links for one purpose.
type Signer struct {
	purpose string
	keys    *Keyset
	now     func() time.Time
}

// New returns a Signer for links made for purpose, such as "export". The
// purpose is signed first, so a link made for one purpose is never accepted
// for another, even under the same keys. now is the clock links are stamped
// and checked against; nil means time.Now.
func New(purpose string, keys *Keyset, now func() time.Time) (*Signer, error) {
	if purpose == "" || strings.Contains(purpose, separator) {
		return nil, errors.New("signedurl: purpose must be non-empty and contain no NUL byte")
	}
	// A zero Keyset has no private key, and signing with it would panic.
	if keys == nil || len(keys.private) != ed25519.PrivateKeySize || len(keys.public) == 0 {
		return nil, errors.New("signedurl: keyset is required and must come from NewKeyset")
	}
	if now == nil {
		now = time.Now
	}
	return &Signer{purpose: purpose, keys: keys, now: now}, nil
}

// Sign returns the link for req, valid for ttl: the path, then req.Query
// followed by exp, kid and sig.
func (s *Signer) Sign(req Request, ttl time.Duration) (string, error) {
	// exp is whole seconds, so a shorter ttl would be cut to an expiry that
	// has already passed.
	if ttl < time.Second {
		return "", errors.New("signedurl: ttl must be at least one second")
	}
	if !methodPattern.MatchString(req.Method) {
		return "", fmt.Errorf("signedurl: method %q must be an upper-case HTTP method", req.Method)
	}
	if err := checkPath(req.Path); err != nil {
		return "", err
	}
	if err := checkSubject(req.Subject); err != nil {
		return "", err
	}
	for _, name := range []string{ParamExpires, ParamKeyID, ParamSignature} {
		if req.Query.Has(name) {
			return "", fmt.Errorf("signedurl: query parameter %q is reserved", name)
		}
	}

	query := req.Query.Encode()
	exp := strconv.FormatInt(s.now().Add(ttl).Unix(), 10)
	sig := ed25519.Sign(s.keys.private, s.message(req.Method, req.Path, query, exp, req.Subject))

	var href strings.Builder
	href.WriteString(req.Path)
	href.WriteByte('?')
	if query != "" {
		href.WriteString(query)
		href.WriteByte('&')
	}
	// None of these need escaping: exp is digits, kid matches kidPattern and
	// sig is base64url.
	for i, param := range [...]struct{ name, value string }{
		{ParamExpires, exp},
		{ParamKeyID, s.keys.activeKID},
		{ParamSignature, encoding.EncodeToString(sig)},
	} {
		if i > 0 {
			href.WriteByte('&')
		}
		href.WriteString(param.name)
		href.WriteByte('=')
		href.WriteString(param.value)
	}
	return href.String(), nil
}

// Verify checks that u, sent with method by subject, is a link this Signer
// signed and that it has not expired. method is the request's method and
// subject comes from the caller's own authentication, never from the link.
//
// On success it returns the link's signed query parameters, without exp, kid
// and sig: together with the path, the only values a handler may trust.
//
// It returns an error wrapping ErrInvalid when the link was not signed for
// this request and subject, and ErrExpired only when it was but has expired,
// so an expired answer never reveals anything about a forged link.
func (s *Signer) Verify(method string, u *url.URL, subject string) (url.Values, error) {
	if u == nil {
		return nil, fmt.Errorf("%w: no URL", ErrInvalid)
	}
	if checkSubject(subject) != nil {
		return nil, fmt.Errorf("%w: no subject", ErrInvalid)
	}
	query, err := url.ParseQuery(u.RawQuery)
	if err != nil {
		return nil, fmt.Errorf("%w: malformed query", ErrInvalid)
	}
	exp, okExp := single(query, ParamExpires)
	kid, okKID := single(query, ParamKeyID)
	encodedSig, okSig := single(query, ParamSignature)
	if !okExp || !okKID || !okSig {
		return nil, fmt.Errorf("%w: exp, kid and sig must each appear once", ErrInvalid)
	}
	expires, err := strconv.ParseInt(exp, 10, 64)
	if err != nil {
		return nil, fmt.Errorf("%w: exp is not a number", ErrInvalid)
	}
	public, ok := s.keys.public[kid]
	if !ok {
		return nil, fmt.Errorf("%w: unknown key ID", ErrInvalid)
	}
	sig, err := encoding.DecodeString(encodedSig)
	if err != nil || len(sig) != ed25519.SignatureSize {
		return nil, fmt.Errorf("%w: malformed signature", ErrInvalid)
	}

	signed := maps.Clone(query)
	delete(signed, ParamExpires)
	delete(signed, ParamKeyID)
	delete(signed, ParamSignature)

	// exp is checked as it was sent, not as parsed, so a link whose exp is
	// rewritten into another form of the same number does not verify.
	msg := s.message(method, u.EscapedPath(), signed.Encode(), exp, subject)
	if !ed25519.Verify(public, msg, sig) {
		return nil, fmt.Errorf("%w: signature does not match", ErrInvalid)
	}
	if !s.now().Before(time.Unix(expires, 0)) {
		return nil, ErrExpired
	}
	return signed, nil
}

// message is the byte string a link's signature covers.
func (s *Signer) message(method, path, query, exp, subject string) []byte {
	return []byte(strings.Join([]string{s.purpose, method, path, query, exp, subject}, separator))
}

// checkPath refuses a path the verifying server could not read back exactly
// as signed: one that is not absolute, carries a query or fragment, is not in
// the escaped form url.URL.EscapedPath gives, or has a "." or ".." segment,
// which browsers resolve before sending.
func checkPath(path string) error {
	u, err := url.Parse(path)
	if err != nil || !strings.HasPrefix(path, "/") || strings.HasPrefix(path, "//") ||
		u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.EscapedPath() != path {
		return fmt.Errorf("signedurl: path %q must be an absolute, escaped URL path with no query or fragment", path)
	}
	for segment := range strings.SplitSeq(path, "/") {
		decoded, err := url.PathUnescape(segment)
		if err != nil || decoded == "." || decoded == ".." {
			return fmt.Errorf("signedurl: path %q has a dot segment", path)
		}
	}
	return nil
}

// checkSubject refuses an empty subject, which would let any caller use the
// link, and one with a NUL byte, which would make the signed parts ambiguous.
func checkSubject(subject string) error {
	if subject == "" || strings.Contains(subject, separator) {
		return errors.New("signedurl: subject must be non-empty and contain no NUL byte")
	}
	return nil
}

// single returns the parameter's value when it appears exactly once.
func single(query url.Values, name string) (string, bool) {
	values := query[name]
	if len(values) != 1 {
		return "", false
	}
	return values[0], true
}
