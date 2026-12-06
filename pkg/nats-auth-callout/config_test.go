package natsauthcallout

import (
	"strings"
	"testing"
)

// setValidEnv populates every required variable; tests then knock out or
// override what they exercise.
func setValidEnv(t *testing.T) {
	t.Helper()

	t.Setenv(envURL, "nats://nats.nats.svc:4222")
	t.Setenv(envUser, "auth")
	t.Setenv(envPassword, "secret")
	t.Setenv(envIssuerSeed, "SA-fake-seed")
	t.Setenv(envProjectAccounts, "my-namespace, billing")
	t.Setenv(envTokenAudience, "nats")
}

func TestNewConfigFromEnv(t *testing.T) {
	setValidEnv(t)

	cfg, err := NewConfigFromEnv()
	if err != nil {
		t.Fatalf("NewConfigFromEnv failed: %v", err)
	}

	if cfg.URL != "nats://nats.nats.svc:4222" {
		t.Errorf("URL = %q", cfg.URL)
	}

	if len(cfg.Audiences) != 1 || cfg.Audiences[0] != "nats" {
		t.Errorf("Audiences = %v, want [nats]", cfg.Audiences)
	}

	if _, ok := cfg.ProjectAccounts["billing"]; !ok {
		t.Errorf("ProjectAccounts = %v, want billing present", cfg.ProjectAccounts)
	}
}

func TestNewConfigFromEnvRequiresAudience(t *testing.T) {
	for name, value := range map[string]string{
		"unset": "",
		"blank": " , ",
	} {
		t.Run(name, func(t *testing.T) {
			setValidEnv(t)
			t.Setenv(envTokenAudience, value)

			if _, err := NewConfigFromEnv(); err == nil || !strings.Contains(err.Error(), envTokenAudience) {
				t.Fatalf("want %s-is-required error, got %v", envTokenAudience, err)
			}
		})
	}
}

func TestNewConfigFromEnvCredentialsArePairValidated(t *testing.T) {
	t.Run("user without password rejected", func(t *testing.T) {
		setValidEnv(t)
		t.Setenv(envPassword, "")

		if _, err := NewConfigFromEnv(); err == nil {
			t.Fatal("want error when only NATS_AUTH_USER is set")
		}
	})

	t.Run("password without user rejected", func(t *testing.T) {
		setValidEnv(t)
		t.Setenv(envUser, "")

		if _, err := NewConfigFromEnv(); err == nil {
			t.Fatal("want error when only NATS_AUTH_PASSWORD is set")
		}
	})

	t.Run("neither set is valid (nkey login)", func(t *testing.T) {
		setValidEnv(t)
		t.Setenv(envUser, "")
		t.Setenv(envPassword, "")

		if _, err := NewConfigFromEnv(); err != nil {
			t.Fatalf("want nkey-login config to pass, got %v", err)
		}
	})
}

func TestNewConfigFromEnvServiceAccountAccounts(t *testing.T) {
	setValidEnv(t)
	t.Setenv(envServiceAccountAccounts, " my-namespace/app-alpha=my-namespace-alpha , my-namespace/app-bravo=my-namespace-bravo,my-namespace/app=my-namespace")

	cfg, err := NewConfigFromEnv()
	if err != nil {
		t.Fatalf("NewConfigFromEnv failed: %v", err)
	}

	want := map[string]string{
		"my-namespace/app-alpha": "my-namespace-alpha",
		"my-namespace/app-bravo": "my-namespace-bravo",
		"my-namespace/app":       "my-namespace",
	}
	if len(cfg.ServiceAccountAccounts) != len(want) {
		t.Fatalf("ServiceAccountAccounts = %v, want %v", cfg.ServiceAccountAccounts, want)
	}

	for k, v := range want {
		if cfg.ServiceAccountAccounts[k] != v {
			t.Errorf("ServiceAccountAccounts[%q] = %q, want %q", k, cfg.ServiceAccountAccounts[k], v)
		}
	}
}

func TestNewConfigFromEnvServiceAccountAccountsUnsetIsEmpty(t *testing.T) {
	setValidEnv(t)

	cfg, err := NewConfigFromEnv()
	if err != nil {
		t.Fatalf("NewConfigFromEnv failed: %v", err)
	}

	if len(cfg.ServiceAccountAccounts) != 0 {
		t.Errorf("ServiceAccountAccounts = %v, want empty", cfg.ServiceAccountAccounts)
	}
}

func TestNewConfigFromEnvServiceAccountAccountsRefused(t *testing.T) {
	for name, value := range map[string]string{
		"no account":                          "my-namespace/app",
		"empty account":                       "my-namespace/app=",
		"no serviceaccount":                   "my-namespace=acct",
		"empty namespace":                     "/app=acct",
		"empty serviceaccount":                "my-namespace/=acct",
		"extra slash":                         "my-namespace/app/x=acct",
		"space in key":                        "my namespace/app=acct",
		"subject characters in account":       "my-namespace/app=a.b",
		"wildcard account":                    "my-namespace/app=>",
		"system account":                      "my-namespace/app=$SYS",
		"callout account":                     "my-namespace/app=AUTH",
		"listed twice":                        "my-namespace/app=a1,my-namespace/app=a2",
		"another project's account":           "my-namespace/app=billing",
		"an employee namespace's account":     "my-namespace/app=emp-someone",
		"a ci namespace's account":            "my-namespace/app=ci-org-repo",
		"one account from two namespaces":     "my-namespace/app=lane-a,billing/app=lane-a",
		"legacy ci namespace's account":       "my-namespace/app=ci",
		"other namespace into my namespace's": "billing/app=my-namespace",
	} {
		t.Run(name, func(t *testing.T) {
			setValidEnv(t)
			t.Setenv(envServiceAccountAccounts, value)

			if _, err := NewConfigFromEnv(); err == nil || !strings.Contains(err.Error(), envServiceAccountAccounts) {
				t.Fatalf("%q: want a %s error, got %v", value, envServiceAccountAccounts, err)
			}
		})
	}
}
