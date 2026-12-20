package userauth

import (
	"context"
	"encoding/json"
	"errors"
	"strings"

	"github.com/ooni/probe-cli/v3/internal/model"
	"golang.org/x/mod/semver"
)

const (
	signCredentialPath     = "/api/v1/sign_credential"
	submitMeasurementPath  = "/api/v1/submit_measurement"
	migrationProtocolFloor = "v0.2.0"
)

// passport implementes credentialFFI
type passport struct {
	// proxy is the proxy URL to route FFI requests through ("" means none).
	proxy string

	// timeout is the per-request timeout in seconds (<= 0 means the default).
	timeout float32

	// userAgent is the user-agent string used by the FFI's http client.
	userAgent string
}

var _ credentialFFI = passport{}

func (p passport) register(url, publicParams, manifestVersion string) (string, error) {
	return Register(url, publicParams, manifestVersion, p.proxy, p.userAgent, p.timeout)
}

func (p passport) submit(url, content, probeCC, probeASN string, cfg *CredentialConfig) (RotatedCredential, error) {
	return Submit(url, content, probeCC, probeASN, p.proxy, p.userAgent, p.timeout, cfg)
}

func (passport) probeID(credentialB64, probeASN, probeCC string) (string, error) {
	return ProbeID(credentialB64, probeASN, probeCC)
}

func (passport) migrateCredential(credentialB64, publicParams string) (string, error) {
	return MigrateCredential(credentialB64, publicParams)
}

func (passport) protocolVersion() (string, error) {
	return ProtocolVersion()
}

// CredentialSubmitter implements [model.Submitter].
type CredentialSubmitter struct {
	registerURL           string
	submitURL             string
	probeCC               string
	probeASN              string
	publicParams          string
	manifestVersion       string
	ageRange              ParamRange
	measurementCountRange ParamRange
	store                 *CredStore
	logger                model.Logger
	fallback              model.Submitter
	ffi                   credentialFFI
}

var _ model.Submitter = &CredentialSubmitter{}

// CredentialSubmitterConfig carries the dependencies for [NewCredentialSubmitter].
type CredentialSubmitterConfig struct {
	// BaseURL is the backend base URL (e.g. https://api.ooni.io). The register
	// and submit endpoints are resolved relative to it.
	BaseURL string

	// ProbeCC and ProbeASN identify the probe (the latter in "ASxxxx" form).
	ProbeCC  string
	ProbeASN string

	// PublicParams, ManifestVersion, AgeRange, MeasurementCountRange come from
	// the manifest and its matched submission policy.
	PublicParams          string
	ManifestVersion       string
	AgeRange              ParamRange
	MeasurementCountRange ParamRange

	// Store persists the credential across runs.
	Store *CredStore

	// Logger is the logger to use.
	Logger model.Logger

	// Fallback is the legacy submitter used when credential submission fails.
	Fallback model.Submitter

	// FFI config
	UserAgent string
	Proxy     string
	Timeout   float32
}

// NewCredentialSubmitter builds a [CredentialSubmitter], registering for a fresh
// credential when there is no usable stored one.
func NewCredentialSubmitter(config CredentialSubmitterConfig, ffi credentialFFI) (*CredentialSubmitter, error) {
	if ffi == nil {
		ffi = passport{
			proxy:     config.Proxy,
			timeout:   config.Timeout,
			userAgent: config.UserAgent,
		}
	}
	baseURL := strings.TrimRight(config.BaseURL, "/")
	cs := &CredentialSubmitter{
		registerURL:           baseURL + signCredentialPath,
		submitURL:             baseURL + submitMeasurementPath,
		probeCC:               config.ProbeCC,
		probeASN:              config.ProbeASN,
		publicParams:          config.PublicParams,
		manifestVersion:       config.ManifestVersion,
		ageRange:              config.AgeRange,
		measurementCountRange: config.MeasurementCountRange,
		store:                 config.Store,
		logger:                config.Logger,
		fallback:              config.Fallback,
		ffi:                   ffi,
	}

	// Reuse the stored credential when it matches the current manifest version,
	// migrating it to the new format first.
	stored := cs.store.Get()
	if stored.Credential != "" && stored.ManifestVersion == cs.manifestVersion {
		if err := cs.maybeMigrate(&stored); err != nil {
			cs.logger.Warnf("userauth: cannot migrate stored credential, registering anew: %s", err.Error())
		} else {
			return cs, nil
		}
	}

	cs.logger.Info("userauth: registering for a new anonymous credential")
	credential, err := cs.ffi.register(cs.registerURL, cs.publicParams, cs.manifestVersion)
	if err != nil {
		return nil, err
	}
	if err := cs.storeCredential(credential); err != nil {
		return nil, err
	}
	return cs, nil
}

// storeCredential persists the given credential for the current manifest,
// stamped with the staticlib's ooniauth protocol version.
func (cs *CredentialSubmitter) storeCredential(credential string) error {
	version, err := cs.ffi.protocolVersion()
	if err != nil {
		cs.logger.Warnf("userauth: cannot read protocol version: %s", err.Error())
	}
	return cs.store.Set(StoredCredential{
		Credential:      credential,
		ManifestVersion: cs.manifestVersion,
		PublicParams:    cs.publicParams,
		ProtocolVersion: version,
	})
}

// maybeMigrate upgrades a stored credential to the current on-wire format when
// its recorded protocol version predates migrationProtocolFloor (or is missing),
// then persists the migrated credential stamped with the current version. It is
// a no-op when the stored credential is already at or above the floor.
func (cs *CredentialSubmitter) maybeMigrate(stored *StoredCredential) error {
	if !credentialNeedsMigration(stored.ProtocolVersion) {
		return nil
	}
	version, err := cs.ffi.protocolVersion()
	if err != nil {
		return err
	}
	migrated, err := cs.ffi.migrateCredential(stored.Credential, stored.PublicParams)
	if err != nil {
		return err
	}
	stored.Credential = migrated
	stored.ProtocolVersion = version
	return cs.store.Set(*stored)
}

// credentialNeedsMigration reports whether a credential stamped with the given
// protocol version predates the current format.
func credentialNeedsMigration(protocolVersion string) bool {
	if protocolVersion == "" {
		return true
	}
	v := protocolVersion
	if !strings.HasPrefix(v, "v") {
		v = "v" + v
	}
	if !semver.IsValid(v) {
		return true
	}
	return semver.Compare(v, migrationProtocolFloor) < 0
}

// submitWithCredential performs the authenticated submission and credential
// rotation. It returns the measurement UID on success.
func (cs *CredentialSubmitter) submitWithCredential(m *model.Measurement) (string, error) {
	stored := cs.store.Get()
	if stored.Credential == "" {
		return "", errors.New("userauth: no stored credential")
	}

	// Stamp the measurement with the probe id derived from the credential, so the
	// uploaded measurement carries the anonymous identity.
	probeID, err := cs.ffi.probeID(stored.Credential, cs.probeASN, cs.probeCC)
	if err != nil {
		return "", err
	}
	m.ProbeID = probeID

	content, err := json.Marshal(m)
	if err != nil {
		return "", err
	}

	config := &CredentialConfig{
		Credential:            stored.Credential,
		PublicParams:          cs.publicParams,
		ManifestVersion:       cs.manifestVersion,
		AgeRange:              cs.ageRange,
		MeasurementCountRange: cs.measurementCountRange,
	}

	result, err := cs.ffi.submit(cs.submitURL, string(content), cs.probeCC, cs.probeASN, config)
	if err != nil {
		return "", err
	}

	cs.logger.Infof("userauth: submission accepted (verification_status=%q)", result.VerificationStatus)
	if result.Error != "" {
		cs.logger.Warnf("userauth: backend reported a non-fatal submission error: %s", result.Error)
	}

	// Persist the rotated credential for the next submission.
	if result.Credential != "" {
		if err := cs.storeCredential(result.Credential); err != nil {
			return "", err
		}
	}

	cs.logger.Infof("Measurement URL: https://explorer.ooni.org/m/%s", result.MeasurementUID)
	return result.MeasurementUID, nil
}

// Submit implements [model.Submitter]. It submits the measurement using the
// stored credential and persists the rotated credential.
func (cs *CredentialSubmitter) Submit(ctx context.Context, m *model.Measurement) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}

	uid, err := cs.submitWithCredential(m)
	if err != nil {
		cs.logger.Warnf("userauth: credential submission failed, falling back to collector: %s", err.Error())
		return cs.fallback.Submit(ctx, m)
	}

	m.MeasurementUID = uid
	return uid, nil
}
