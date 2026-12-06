// Package natsauthcallout implements a NATS auth-callout responder.
//
// A shared NATS broker delegates client authentication to this service
// (config-mode auth_callout). Connecting clients present their Kubernetes
// ServiceAccount token as the NATS auth token; the service validates it via
// the TokenReview API and answers with a signed user JWT that places the
// client into the right NATS account, giving per-project isolation on one
// broker without distributing NATS credentials.
//
// Mapping rule (v2 — uniform across tenancy tiers, every tenant
// namespace gets a DEDICATED account of the same name):
//   - namespace listed in NATS_PROJECT_ACCOUNTS       → account = namespace
//   - namespace "emp-<slug>" (non-empty slug)          → account = namespace
//   - namespace "ci-<org>-<repo>" (both non-empty)     → account = namespace
//   - namespace exactly "ci" (legacy, transitional)    → account = namespace
//   - anything else                                    → rejected
//
// A ServiceAccount listed in NATS_SERVICE_ACCOUNT_ACCOUNTS is matched
// before the namespace rule and maps to the account it names, so several
// deployments sharing one namespace can each have an account of their own.
package natsauthcallout

import (
	"errors"
	"fmt"
	"os"
	"regexp"
	"strings"

	"github.com/nats-io/nkeys"
)

// Environment variable names and defaults.
const (
	// envURL is the NATS server URL. Default: nats://127.0.0.1:4222.
	envURL = "NATS_URL"
	// envUser is an OPTIONAL user/password override for the service's own
	// broker login. Default (both unset): the service logs in with the
	// USER-nkey re-encoding of the issuer seed — the broker pins that
	// public key in auth_callout.auth_users, so no extra credential exists.
	envUser = "NATS_AUTH_USER"
	// envPassword pairs with envUser; set both or neither.
	envPassword = "NATS_AUTH_PASSWORD" //nolint:gosec // env var name, not a credential
	// envIssuerSeed is the nkey ACCOUNT seed ("SA...") that signs
	// authorization responses; must match auth_callout.issuer (required).
	envIssuerSeed = "NATS_ISSUER_SEED"
	// envProjectAccounts is the comma-separated allowed-projects list;
	// each listed namespace maps to the NATS account of the same name.
	envProjectAccounts = "NATS_PROJECT_ACCOUNTS"
	// envServiceAccountAccounts is the comma-separated list of
	// "<namespace>/<serviceaccount>=<account>" entries: a client
	// authenticated as that ServiceAccount maps to that account, ahead of
	// the namespace rule. Lets several deployments that share one
	// namespace each have an account of their own.
	envServiceAccountAccounts = "NATS_SERVICE_ACCOUNT_ACCOUNTS"
	// envTokenAudience is the comma-separated TokenReview audience list
	// (required). Kubernetes interprets an EMPTY audiences list as
	// "validate against the API server's own audiences" — not "no
	// restriction" — so the contract is explicit: SA tokens must be
	// projected with one of these audiences.
	envTokenAudience = "NATS_TOKEN_AUDIENCE" //nolint:gosec // env var name, not a credential
	// envHealthAddr is the listen address for /healthz + /readyz.
	// Default: :8080.
	envHealthAddr = "NATS_HEALTH_ADDR"

	defaultURL = "nats://127.0.0.1:4222"

	// defaultHealthAddr serves the kubelet probes.
	defaultHealthAddr = ":8080"
)

// Config holds the runtime configuration, loaded from the environment.
type (
	Config struct {
		// URL is the NATS server to connect to. Env: NATS_URL.
		URL string

		// User optionally overrides the broker login with user/password
		// auth (see envUser). Empty: nkey login derived from IssuerSeed.
		// Env: NATS_AUTH_USER.
		User string

		// Password pairs with User. Env: NATS_AUTH_PASSWORD.
		Password string

		// IssuerSeed is the account nkey seed ("SA...") used to sign
		// authorization responses and user JWTs. Env: NATS_ISSUER_SEED.
		IssuerSeed string

		// ProjectAccounts is the set of namespaces that map 1:1 to a NATS
		// account of the same name. Env: NATS_PROJECT_ACCOUNTS (comma-sep).
		ProjectAccounts map[string]struct{}

		// ServiceAccountAccounts maps "<namespace>/<serviceaccount>" to
		// the NATS account a client authenticated as that ServiceAccount
		// lands in, ahead of the namespace rule.
		// Env: NATS_SERVICE_ACCOUNT_ACCOUNTS (comma-sep "ns/sa=account").
		ServiceAccountAccounts map[string]string

		// Audiences restricts TokenReview to these audiences (required —
		// see envTokenAudience). Env: NATS_TOKEN_AUDIENCE (comma-sep).
		Audiences []string

		// HealthAddr is the /healthz + /readyz listen address.
		// Env: NATS_HEALTH_ADDR.
		HealthAddr string
	}
)

// NewConfigFromEnv builds a Config from environment variables.
func NewConfigFromEnv() (*Config, error) {
	cfg := &Config{
		URL:             envOrDefault(envURL, defaultURL),
		User:            os.Getenv(envUser),
		Password:        os.Getenv(envPassword),
		IssuerSeed:      os.Getenv(envIssuerSeed),
		ProjectAccounts: parseSet(os.Getenv(envProjectAccounts)),
		Audiences:       parseList(os.Getenv(envTokenAudience)),
		HealthAddr:      envOrDefault(envHealthAddr, defaultHealthAddr),
	}

	saAccounts, err := parseServiceAccountAccounts(os.Getenv(envServiceAccountAccounts), cfg.ProjectAccounts)
	if err != nil {
		return nil, err
	}

	cfg.ServiceAccountAccounts = saAccounts

	if (cfg.User == "") != (cfg.Password == "") {
		return nil, fmt.Errorf("%s and %s must be set together or not at all", envUser, envPassword)
	}

	if cfg.IssuerSeed == "" {
		return nil, fmt.Errorf("%s is required", envIssuerSeed)
	}

	if len(cfg.Audiences) == 0 {
		return nil, fmt.Errorf(
			"%s is required: an empty TokenReview audiences list means \"validate against the API server's own audiences\", not \"no restriction\"",
			envTokenAudience)
	}

	return cfg, nil
}

// IssuerKeyPair parses and validates the issuer seed as an ACCOUNT nkey.
func (c *Config) IssuerKeyPair() (nkeys.KeyPair, error) {
	kp, err := nkeys.FromSeed([]byte(c.IssuerSeed))
	if err != nil {
		return nil, fmt.Errorf("parse %s: %w", envIssuerSeed, err)
	}

	pub, err := kp.PublicKey()
	if err != nil {
		return nil, fmt.Errorf("derive issuer public key: %w", err)
	}

	if !nkeys.IsValidPublicAccountKey(pub) {
		return nil, errors.New(envIssuerSeed + " is not an account seed (want \"SA...\")")
	}

	return kp, nil
}

// accountNamePattern is what an account named by a ServiceAccount entry
// may look like: the characters a namespace or a dash-joined namespace and
// suffix uses. No '.', '*', '>' or whitespace (subject syntax), no '$'
// (system accounts).
var accountNamePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]*$`)

// calloutAccount is the account the responder itself lives in; no client
// may be placed there (it would see every authorization request).
const calloutAccount = "AUTH"

// parseServiceAccountAccounts parses NATS_SERVICE_ACCOUNT_ACCOUNTS. Every
// entry is "<namespace>/<serviceaccount>=<account>". Refused, so that a
// mistake stops the start instead of placing a client in the wrong account:
//   - a malformed entry, or an account name outside accountNamePattern;
//   - the callout's own account;
//   - the same ServiceAccount listed twice;
//   - an account that the namespace rule gives to a DIFFERENT namespace
//     (an entry may not reach into another tenant's account);
//   - one account named by entries of two different namespaces (an
//     account an entry creates belongs to one namespace).
func parseServiceAccountAccounts(raw string, projectAccounts map[string]struct{}) (map[string]string, error) {
	out := map[string]string{}
	owner := map[string]string{} // account -> the namespace whose entries name it

	for _, entry := range parseList(raw) {
		key, account, ok := strings.Cut(entry, "=")
		key, account = strings.TrimSpace(key), strings.TrimSpace(account)

		namespace, name, split := strings.Cut(key, "/")
		if !ok || !split || namespace == "" || name == "" || account == "" ||
			strings.ContainsAny(key, " \t=") || strings.Contains(name, "/") {
			return nil, fmt.Errorf("%s: entry %q is not <namespace>/<serviceaccount>=<account>",
				envServiceAccountAccounts, entry)
		}

		if !accountNamePattern.MatchString(account) {
			return nil, fmt.Errorf("%s: entry %q: account %q is not a valid account name",
				envServiceAccountAccounts, entry, account)
		}

		if account == calloutAccount {
			return nil, fmt.Errorf("%s: entry %q: account %s is the callout's own account",
				envServiceAccountAccounts, entry, calloutAccount)
		}

		if _, dup := out[key]; dup {
			return nil, fmt.Errorf("%s: serviceaccount %s is listed twice", envServiceAccountAccounts, key)
		}

		if account != namespace {
			if _, err := AccountForNamespace(account, projectAccounts); err == nil {
				return nil, fmt.Errorf("%s: entry %q: account %q belongs to namespace %q",
					envServiceAccountAccounts, entry, account, account)
			}
		}

		if prev, seen := owner[account]; seen && prev != namespace {
			return nil, fmt.Errorf("%s: account %q is named by serviceaccounts of two namespaces, %q and %q",
				envServiceAccountAccounts, account, prev, namespace)
		}

		owner[account] = namespace
		out[key] = account
	}

	return out, nil
}

// parseList splits a comma-separated list, trimming blanks.
func parseList(raw string) []string {
	var items []string

	for _, item := range strings.Split(raw, ",") {
		if item = strings.TrimSpace(item); item != "" {
			items = append(items, item)
		}
	}

	return items
}

// parseSet is parseList as a membership set.
func parseSet(raw string) map[string]struct{} {
	set := map[string]struct{}{}
	for _, item := range parseList(raw) {
		set[item] = struct{}{}
	}

	return set
}

func envOrDefault(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}

	return fallback
}
