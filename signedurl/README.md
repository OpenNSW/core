# signedurl

`github.com/OpenNSW/core/signedurl` signs a request a server hands to one user as a link, and verifies that link when
the user sends it back. It uses only the standard library.

A link authorizes one method on one path with a fixed set of query parameters, for one subject, until it expires.
Another path, method or parameter, a later expiry or a different user all fail verification. The subject (such as the
authenticated user's ID) is signed but never written into the link: the verifying server reads it from the caller's own
authentication, so a leaked link is useless to anyone else.

The package only signs and verifies. It does not decide what a link may point at, read configuration, map errors to HTTP
statuses or audit: the caller does.

## How it works

```mermaid
sequenceDiagram
    participant C as Client
    participant S as Server

    Note over S: Holds the keyset, so only the server can sign
    C->>S: Request a view
    S->>S: Sign(method, path, query, subject, ttl)
    S-->>C: View containing the signed link
    Note over C: The link is only data until it is sent back
    C->>S: POST the link, authenticated as the same user
    S->>S: Authenticate the caller to get the subject
    S->>S: Verify(method, URL, subject)
    alt ErrInvalid
        S-->>C: Refuse
    else ErrExpired
        S-->>C: Refuse, the client can ask for a fresh link
    else valid
        S->>S: Handle the request using the returned params
        S-->>C: Result
    end
```

## Usage

```go
key, err := signedurl.ParseSeed(cfg.Key) // 32 random bytes in base64: openssl rand -base64 32
keys, err := signedurl.NewKeyset("2026-12", map[string]ed25519.PrivateKey{"2026-12": key})
signer, err := signedurl.New("export", keys, nil) // nil clock means time.Now

// When building the link: the path must already be escaped (url.PathEscape each value).
href, err := signer.Sign(signedurl.Request{
    Method:  "POST",
    Path:    "/api/v1/reports/" + url.PathEscape(reportID) + "/export",
    Query:   url.Values{"format": {"csv"}},
    Subject: userID,
}, 5*time.Minute)
// /api/v1/reports/RPT-42/export?format=csv&exp=1797230000&kid=2026-12&sig=<signature>

// When the link comes back, after the caller is authenticated:
params, err := signer.Verify(r.Method, r.URL, userID)
switch {
case errors.Is(err, signedurl.ErrExpired): // intact, but too late
case errors.Is(err, signedurl.ErrInvalid): // forged, altered or someone else's
}
// params holds the signed query (format=csv), without exp, kid and sig.
```

## What is signed

The parts below, joined with a NUL byte:

| Part    | Example                         |
|---------|---------------------------------|
| purpose | `export`                        |
| method  | `POST`                          |
| path    | `/api/v1/reports/RPT-42/export` |
| query   | `format=csv`, sorted by name    |
| exp     | `1797230000`                    |
| subject | `user-7`                        |

`kid` is not signed: it only selects the key that checks the signature. The purpose comes first, so a link made for
one purpose is never accepted for another under the same keys.

## Rules

- `Sign` refuses a path that is not absolute and escaped, has a query or fragment, or has a `.` or `..` segment
  (browsers resolve those before sending, so the link could never verify). A `{` or `}` is not escaped, so a path
  with an unfilled `{placeholder}` is refused too. It refuses query parameters named `exp`,
  `kid` or `sig`, an empty subject and a `ttl` under one second (`exp` is whole seconds).
- `Verify` requires `exp`, `kid` and `sig` exactly once each. It checks the signature before the expiry, so
  `ErrExpired` is returned only for a link that was genuinely signed for this request and subject.
- A link is accepted while the clock is before `exp`.
- Errors wrap `ErrInvalid` or are `ErrExpired`. Tell the client only which of the two it was, never the reason.

## Keys and rotation

Each key is an Ed25519 private key, configured as its 32-byte seed. The public key is derived from it. The active key
signs every new link; every key in the set verifies links that name it.

To rotate across several servers:

1. Add the new key to every server, keeping the old one active.
2. Make the new key active.
3. Remove the old key once every link it signed has expired.

Activating a key before every server holds it would make links signed by the updated servers fail on the others.
