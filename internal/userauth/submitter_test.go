package userauth

import (
	"context"
	"errors"
	"testing"

	"github.com/ooni/probe-cli/v3/internal/kvstore"
	"github.com/ooni/probe-cli/v3/internal/mocks"
	"github.com/ooni/probe-cli/v3/internal/model"
)

// fakeFFI mocks credentialFFI.
type fakeFFI struct {
	MockRegister          func(url, publicParams, manifestVersion string) (string, error)
	MockSubmit            func(url, content, probeCC, probeASN string, cfg *CredentialConfig) (RotatedCredential, error)
	MockProbeID           func(credentialB64, probeASN, probeCC string) (string, error)
	MockMigrateCredential func(credentialB64, publicParams string) (string, error)
	MockProtocolVersion   func() (string, error)
}

func (f *fakeFFI) register(url, publicParams, manifestVersion string) (string, error) {
	return f.MockRegister(url, publicParams, manifestVersion)
}

func (f *fakeFFI) submit(url, content, probeCC, probeASN string, cfg *CredentialConfig) (RotatedCredential, error) {
	return f.MockSubmit(url, content, probeCC, probeASN, cfg)
}

func (f *fakeFFI) probeID(credentialB64, probeASN, probeCC string) (string, error) {
	return f.MockProbeID(credentialB64, probeASN, probeCC)
}

func (f *fakeFFI) migrateCredential(credentialB64, publicParams string) (string, error) {
	return f.MockMigrateCredential(credentialB64, publicParams)
}

func (f *fakeFFI) protocolVersion() (string, error) {
	return f.MockProtocolVersion()
}

func testConfig(store *CredStore, fallback model.Submitter) CredentialSubmitterConfig {
	return CredentialSubmitterConfig{
		BaseURL:         "https://api.example.org",
		ProbeCC:         "IT",
		ProbeASN:        "AS1234",
		PublicParams:    "pp",
		ManifestVersion: "v1",
		Store:           store,
		Logger:          model.DiscardLogger,
		Fallback:        fallback,
	}
}

func TestCredentialNeedsMigration(t *testing.T) {
	cases := []struct {
		name    string
		version string
		want    bool
	}{
		{"absent", "", true},
		{"older without v prefix", "0.1.9", true},
		{"older with v prefix", "v0.1.9", true},
		{"at the floor", "0.2.0", false},
		{"at the floor with v prefix", "v0.2.0", false},
		{"newer patch", "0.2.1", false},
		{"newer minor compared numerically not lexically", "0.10.0", false},
		{"not valid semver", "garbage", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := credentialNeedsMigration(tc.version); got != tc.want {
				t.Fatalf("credentialNeedsMigration(%q) = %v, want %v", tc.version, got, tc.want)
			}
		})
	}
}

func TestNewCredentialSubmitter(t *testing.T) {
	t.Run("reuses a current credential without registering or migrating", func(t *testing.T) {
		store := NewCredStore(&kvstore.Memory{})
		_ = store.Set(StoredCredential{Credential: "cred", ManifestVersion: "v1", PublicParams: "pp", ProtocolVersion: "0.2.0"})
		ffi := &fakeFFI{
			MockRegister: func(url, publicParams, manifestVersion string) (string, error) {
				t.Fatal("unexpected register call")
				return "", nil
			},
			MockMigrateCredential: func(credentialB64, publicParams string) (string, error) {
				t.Fatal("unexpected migrate call")
				return "", nil
			},
		}

		if _, err := NewCredentialSubmitter(testConfig(store, nil), ffi); err != nil {
			t.Fatal(err)
		}

		if got := store.Get(); got.Credential != "cred" || got.ProtocolVersion != "0.2.0" {
			t.Fatalf("stored credential changed: %+v", got)
		}
	})

	t.Run("migrates a stale credential and re-stamps the version", func(t *testing.T) {
		store := NewCredStore(&kvstore.Memory{})
		_ = store.Set(StoredCredential{Credential: "old", ManifestVersion: "v1", PublicParams: "pp", ProtocolVersion: "0.1.9"})
		migrateCalls := 0
		var gotCred, gotParams string
		ffi := &fakeFFI{
			MockProtocolVersion: func() (string, error) { return "0.2.0", nil },
			MockMigrateCredential: func(credentialB64, publicParams string) (string, error) {
				migrateCalls++
				gotCred, gotParams = credentialB64, publicParams
				return "migrated", nil
			},
			MockRegister: func(url, publicParams, manifestVersion string) (string, error) {
				t.Fatal("unexpected register call")
				return "", nil
			},
		}

		if _, err := NewCredentialSubmitter(testConfig(store, nil), ffi); err != nil {
			t.Fatal(err)
		}

		if migrateCalls != 1 {
			t.Fatalf("expected 1 migrate, got %d", migrateCalls)
		}
		if gotCred != "old" || gotParams != "pp" {
			t.Fatalf("migrate called with wrong args: cred=%q params=%q", gotCred, gotParams)
		}
		if got := store.Get(); got.Credential != "migrated" || got.ProtocolVersion != "0.2.0" {
			t.Fatalf("expected migrated credential stamped 0.2.0, got %+v", got)
		}
	})

	t.Run("migrates when the protocol version is absent", func(t *testing.T) {
		store := NewCredStore(&kvstore.Memory{})
		_ = store.Set(StoredCredential{Credential: "legacy", ManifestVersion: "v1", PublicParams: "pp"})
		migrateCalls := 0
		ffi := &fakeFFI{
			MockProtocolVersion: func() (string, error) { return "0.2.0", nil },
			MockMigrateCredential: func(credentialB64, publicParams string) (string, error) {
				migrateCalls++
				return "migrated", nil
			},
		}

		if _, err := NewCredentialSubmitter(testConfig(store, nil), ffi); err != nil {
			t.Fatal(err)
		}

		if migrateCalls != 1 {
			t.Fatalf("expected migrate, got %d", migrateCalls)
		}
		if got := store.Get(); got.Credential != "migrated" || got.ProtocolVersion != "0.2.0" {
			t.Fatalf("got %+v", got)
		}
	})

	t.Run("registers a new credential when migration fails", func(t *testing.T) {
		store := NewCredStore(&kvstore.Memory{})
		_ = store.Set(StoredCredential{Credential: "old", ManifestVersion: "v1", PublicParams: "pp", ProtocolVersion: "0.1.9"})
		migrateCalls := 0
		registerCalls := 0
		ffi := &fakeFFI{
			MockProtocolVersion: func() (string, error) { return "0.2.0", nil },
			MockMigrateCredential: func(credentialB64, publicParams string) (string, error) {
				migrateCalls++
				return "", errors.New("boom")
			},
			MockRegister: func(url, publicParams, manifestVersion string) (string, error) {
				registerCalls++
				return "fresh", nil
			},
		}

		if _, err := NewCredentialSubmitter(testConfig(store, nil), ffi); err != nil {
			t.Fatal(err)
		}

		if migrateCalls != 1 {
			t.Fatalf("expected 1 migrate, got %d", migrateCalls)
		}
		if registerCalls != 1 {
			t.Fatalf("expected 1 register, got %d", registerCalls)
		}

		// A failed migration must fall back to registering a fresh credential.
		if got := store.Get(); got.Credential != "fresh" || got.ProtocolVersion != "0.2.0" {
			t.Fatalf("expected freshly registered credential stamped 0.2.0, got %+v", got)
		}
	})

	t.Run("registers when the manifest version changed", func(t *testing.T) {
		store := NewCredStore(&kvstore.Memory{})
		_ = store.Set(StoredCredential{Credential: "old", ManifestVersion: "v0", PublicParams: "pp", ProtocolVersion: "0.2.0"})
		registerCalls := 0
		ffi := &fakeFFI{
			MockProtocolVersion: func() (string, error) { return "0.2.0", nil },
			MockRegister: func(url, publicParams, manifestVersion string) (string, error) {
				registerCalls++
				return "fresh", nil
			},
			MockMigrateCredential: func(credentialB64, publicParams string) (string, error) {
				t.Fatal("unexpected migrate call")
				return "", nil
			},
		}

		if _, err := NewCredentialSubmitter(testConfig(store, nil), ffi); err != nil {
			t.Fatal(err)
		}

		if registerCalls != 1 {
			t.Fatalf("expected register, got %d", registerCalls)
		}
		if got := store.Get(); got.Credential != "fresh" || got.ManifestVersion != "v1" || got.ProtocolVersion != "0.2.0" {
			t.Fatalf("got %+v", got)
		}
	})

	t.Run("registers when the store is empty", func(t *testing.T) {
		store := NewCredStore(&kvstore.Memory{})
		registerCalls := 0
		ffi := &fakeFFI{
			MockProtocolVersion: func() (string, error) { return "0.2.0", nil },
			MockRegister: func(url, publicParams, manifestVersion string) (string, error) {
				registerCalls++
				return "fresh", nil
			},
		}

		if _, err := NewCredentialSubmitter(testConfig(store, nil), ffi); err != nil {
			t.Fatal(err)
		}

		if registerCalls != 1 {
			t.Fatalf("expected register, got %d", registerCalls)
		}
		if got := store.Get(); got.Credential != "fresh" {
			t.Fatalf("got %+v", got)
		}
	})

	t.Run("propagates a registration error", func(t *testing.T) {
		store := NewCredStore(&kvstore.Memory{})
		ffi := &fakeFFI{
			MockRegister: func(url, publicParams, manifestVersion string) (string, error) {
				return "", errors.New("register failed")
			},
		}

		if _, err := NewCredentialSubmitter(testConfig(store, nil), ffi); err == nil {
			t.Fatal("expected an error")
		}
	})
}

func TestCredentialSubmitterSubmit(t *testing.T) {
	seed := func() *CredStore {
		store := NewCredStore(&kvstore.Memory{})
		_ = store.Set(StoredCredential{Credential: "cred", ManifestVersion: "v1", PublicParams: "pp", ProtocolVersion: "0.2.0"})
		return store
	}

	t.Run("rotates and stamps the credential on success", func(t *testing.T) {
		store := seed()
		ffi := &fakeFFI{
			MockProtocolVersion: func() (string, error) { return "0.2.0", nil },
			MockProbeID: func(credentialB64, probeASN, probeCC string) (string, error) {
				return "probe-id", nil
			},
			MockSubmit: func(url, content, probeCC, probeASN string, cfg *CredentialConfig) (RotatedCredential, error) {
				return RotatedCredential{Credential: "rotated", MeasurementUID: "uid-123"}, nil
			},
		}
		cs, err := NewCredentialSubmitter(testConfig(store, nil), ffi)
		if err != nil {
			t.Fatal(err)
		}

		m := &model.Measurement{}
		uid, err := cs.Submit(context.Background(), m)
		if err != nil {
			t.Fatal(err)
		}

		if uid != "uid-123" || m.MeasurementUID != "uid-123" {
			t.Fatalf("unexpected uid=%q measurementUID=%q", uid, m.MeasurementUID)
		}
		if m.ProbeID != "probe-id" {
			t.Fatalf("unexpected probeID=%q", m.ProbeID)
		}
		if got := store.Get(); got.Credential != "rotated" || got.ProtocolVersion != "0.2.0" {
			t.Fatalf("expected rotated credential stamped 0.2.0, got %+v", got)
		}
	})

	t.Run("keeps the existing credential when submission is accepted without rotation", func(t *testing.T) {
		store := seed()
		fallback := &mocks.Submitter{MockSubmit: func(ctx context.Context, m *model.Measurement) (string, error) {
			t.Fatal("unexpected fallback call")
			return "", nil
		}}
		ffi := &fakeFFI{
			MockProbeID: func(credentialB64, probeASN, probeCC string) (string, error) {
				return "probe-id", nil
			},
			MockSubmit: func(url, content, probeCC, probeASN string, cfg *CredentialConfig) (RotatedCredential, error) {
				// Accepted (no error) but no rotated credential came back.
				return RotatedCredential{Credential: "", MeasurementUID: "uid-xyz"}, nil
			},
		}
		cs, err := NewCredentialSubmitter(testConfig(store, fallback), ffi)
		if err != nil {
			t.Fatal(err)
		}

		m := &model.Measurement{}
		uid, err := cs.Submit(context.Background(), m)
		if err != nil {
			t.Fatal(err)
		}

		if uid != "uid-xyz" || m.MeasurementUID != "uid-xyz" {
			t.Fatalf("unexpected uid=%q measurementUID=%q", uid, m.MeasurementUID)
		}
		if got := store.Get(); got.Credential != "cred" {
			t.Fatalf("expected existing credential preserved, got %+v", got)
		}
	})

	t.Run("falls back to the collector when submission fails", func(t *testing.T) {
		store := seed()
		fallbackCalled := false
		fallback := &mocks.Submitter{MockSubmit: func(ctx context.Context, m *model.Measurement) (string, error) {
			fallbackCalled = true
			return "fallback-uid", nil
		}}
		ffi := &fakeFFI{
			MockProbeID: func(credentialB64, probeASN, probeCC string) (string, error) {
				return "probe-id", nil
			},
			MockSubmit: func(url, content, probeCC, probeASN string, cfg *CredentialConfig) (RotatedCredential, error) {
				return RotatedCredential{}, errors.New("submit failed")
			},
		}
		cs, err := NewCredentialSubmitter(testConfig(store, fallback), ffi)
		if err != nil {
			t.Fatal(err)
		}

		uid, err := cs.Submit(context.Background(), &model.Measurement{})
		if err != nil {
			t.Fatal(err)
		}
		if !fallbackCalled || uid != "fallback-uid" {
			t.Fatalf("expected fallback, called=%v uid=%q", fallbackCalled, uid)
		}
	})

	t.Run("falls back when deriving the probe id fails", func(t *testing.T) {
		store := seed()
		fallback := &mocks.Submitter{MockSubmit: func(ctx context.Context, m *model.Measurement) (string, error) {
			return "fallback-uid", nil
		}}
		ffi := &fakeFFI{
			MockProbeID: func(credentialB64, probeASN, probeCC string) (string, error) {
				return "", errors.New("probe id failed")
			},
		}
		cs, err := NewCredentialSubmitter(testConfig(store, fallback), ffi)
		if err != nil {
			t.Fatal(err)
		}

		uid, err := cs.Submit(context.Background(), &model.Measurement{})
		if err != nil {
			t.Fatal(err)
		}
		if uid != "fallback-uid" {
			t.Fatalf("expected fallback uid, got %q", uid)
		}
	})

	t.Run("returns the context error without touching the FFI when the context is cancelled", func(t *testing.T) {
		store := seed()
		fallbackCalled := false
		fallback := &mocks.Submitter{MockSubmit: func(ctx context.Context, m *model.Measurement) (string, error) {
			fallbackCalled = true
			return "fallback-uid", nil
		}}
		ffi := &fakeFFI{
			MockProbeID: func(credentialB64, probeASN, probeCC string) (string, error) {
				t.Fatal("unexpected probeID call on a cancelled context")
				return "", nil
			},
			MockSubmit: func(url, content, probeCC, probeASN string, cfg *CredentialConfig) (RotatedCredential, error) {
				t.Fatal("unexpected submit call on a cancelled context")
				return RotatedCredential{}, nil
			},
		}
		cs, err := NewCredentialSubmitter(testConfig(store, fallback), ffi)
		if err != nil {
			t.Fatal(err)
		}

		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		uid, err := cs.Submit(ctx, &model.Measurement{})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", err)
		}
		if uid != "" {
			t.Fatalf("expected empty uid, got %q", uid)
		}
		if fallbackCalled {
			t.Fatal("fallback must not be used on a cancelled context")
		}
	})
}
