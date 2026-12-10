package v3

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/nklmilojevic/telecine/internal/config"
	"github.com/nklmilojevic/telecine/internal/store"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

const settingKeySessionGeneration = "browser_session_generation"

type pendingAPIKeyRotation struct {
	PreviousFingerprint    string              `json:"previousFingerprint"`
	NextFingerprint        string              `json:"nextFingerprint"`
	SupersededFingerprints []string            `json:"supersededFingerprints"`
	SessionGeneration      string              `json:"sessionGeneration"`
	HostConfig             *HostConfigResource `json:"hostConfig,omitempty"`
	// Older journal records held the entire host setting, including credentials.
	PreserveHostSecrets bool `json:"preserveHostSecrets,omitempty"`
}

func (s *Server) recoverAPIKeyRotation(ctx context.Context) error {
	row, err := s.store.ReadQueries().GetSetting(ctx, store.PendingAPIKeyRotationSetting)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	var pending pendingAPIKeyRotation
	if err := json.Unmarshal([]byte(row.ValueJson), &pending); err != nil {
		return err
	}
	if pending.NextFingerprint == "" || pending.PreviousFingerprint == pending.NextFingerprint ||
		pending.SessionGeneration == "" || (pending.HostConfig != nil && pending.HostConfig.APIKey != "") {
		return errors.New("invalid pending API key rotation")
	}

	configured := s.currentAPIKey()
	if s.isAPIKeyManagedByEnv() {
		// The environment override is not part of the file transition.
		configured, err = config.ReadFileAPIKey(s.configPath)
		if err != nil {
			return err
		}
	}
	fingerprint := apiKeyFingerprint(configured)
	if fingerprint != pending.PreviousFingerprint && fingerprint != pending.NextFingerprint {
		return errors.New("configured API key does not match either side of the pending rotation")
	}
	if err := s.syncConfigDir(s.configPath); err != nil {
		return fmt.Errorf("sync config directory: %w", err)
	}
	if fingerprint == pending.PreviousFingerprint {
		return s.store.WriteQueries().DeleteSetting(ctx, store.PendingAPIKeyRotationSetting)
	}
	return s.finishAPIKeyRotation(ctx, pending, true)
}

func (s *Server) loadSessionGeneration(ctx context.Context) error {
	row, err := s.store.ReadQueries().GetSetting(ctx, settingKeySessionGeneration)
	if errors.Is(err, sql.ErrNoRows) {
		return nil // Keep existing signatures until the first rotation.
	}
	if err != nil {
		return err
	}
	return json.Unmarshal([]byte(row.ValueJson), &s.sessionGeneration)
}

func (s *Server) finishAPIKeyRotation(ctx context.Context, pending pendingAPIKeyRotation, journaled bool) error {
	return s.store.WithDurableTx(ctx, func(q *sqlc.Queries) error {
		if pending.HostConfig != nil {
			host := *pending.HostConfig
			if pending.PreserveHostSecrets {
				var committed HostConfigResource
				row, err := q.GetSetting(ctx, settingKeyHost)
				if err != nil && !errors.Is(err, sql.ErrNoRows) {
					return err
				}
				if strings.TrimSpace(row.ValueJson) != "" {
					if err := json.Unmarshal([]byte(row.ValueJson), &committed); err != nil {
						return fmt.Errorf("read committed host settings: %w", err)
					}
				}
				host.setRotationSecrets(committed.rotationSecrets())
			}
			if err := s.saveSettingJSONTx(ctx, q, settingKeyHost, host); err != nil {
				return err
			}
		}
		if err := s.saveSettingJSONTx(ctx, q, settingKeySupersededAPIKeys, pending.SupersededFingerprints); err != nil {
			return err
		}
		if err := s.saveSettingJSONTx(ctx, q, settingKeySessionGeneration, pending.SessionGeneration); err != nil {
			return err
		}
		if journaled {
			return q.DeleteSetting(ctx, store.PendingAPIKeyRotationSetting)
		}
		return nil
	})
}

// rotateAPIKey runs under withCredentialWrite. The journal bridges the config rename and the DB commit.
func (s *Server) rotateAPIKey(w http.ResponseWriter, r *http.Request, state credentialSnapshot, nextKey string, host *HostConfigResource) error {
	ctx := r.Context()
	previousKey := state.apiKey
	if nextKey == "" || nextKey == previousKey {
		return errors.New("API key rotation requires a different non-empty key")
	}
	expiry, verified := s.browserSessionExpiry(r, state)
	if s.redactor != nil {
		s.redactor.AddSecrets(nextKey)
	}
	generation, err := config.GenerateAPIKey()
	if err != nil {
		return fmt.Errorf("generate browser session generation: %w", err)
	}
	pending := pendingAPIKeyRotation{
		PreviousFingerprint:    apiKeyFingerprint(previousKey),
		NextFingerprint:        apiKeyFingerprint(nextKey),
		SupersededFingerprints: s.nextSupersededAPIKeyFingerprints(previousKey, nextKey),
		SessionGeneration:      generation,
	}
	if host != nil {
		snapshot := *host
		snapshot.APIKey, snapshot.PasswordConfirmation = "", ""
		snapshot.setRotationSecrets([4]string{})
		pending.HostConfig = &snapshot
		pending.PreserveHostSecrets = true
	}
	journaled := s.configPath != ""
	if journaled {
		if err := s.syncConfigDir(s.configPath); err != nil {
			return fmt.Errorf("cannot rotate API key without durable config directory sync: %w", err)
		}
		if err := s.store.WithDurableTx(ctx, func(q *sqlc.Queries) error {
			if err := store.CheckNoPendingAPIKeyRotation(ctx, q); err != nil {
				return err
			}
			return s.saveSettingJSONTx(ctx, q, store.PendingAPIKeyRotationSetting, pending)
		}); err != nil {
			return err
		}
		if err := config.ReplaceFileAPIKey(s.configPath, previousKey, nextKey); err != nil {
			return s.discardAPIKeyRotation(ctx, fmt.Errorf("persist API key: %w", err))
		}
		if err := s.syncConfigDir(s.configPath); err != nil {
			return fmt.Errorf("sync config directory: %w; restart to reconcile the pending rotation", err)
		}
	}
	if err := s.finishAPIKeyRotation(ctx, pending, journaled); err != nil {
		if !journaled {
			return err
		}
		if rollbackErr := config.ReplaceFileAPIKey(s.configPath, nextKey, previousKey); rollbackErr != nil {
			return fmt.Errorf("%w (config rollback failed: %v; restart to reconcile the pending rotation)", err, rollbackErr)
		}
		if syncErr := s.syncConfigDir(s.configPath); syncErr != nil {
			return fmt.Errorf("%w (sync config rollback: %v; restart to reconcile the pending rotation)", err, syncErr)
		}
		return s.discardAPIKeyRotation(ctx, err)
	}
	s.setAPIKey(nextKey, generation)
	if state.Method == config.AuthMethodForms && verified {
		state.apiKey, state.sessionGeneration = nextKey, generation
		s.setSessionCookieWithExpiry(w, r, state, expiry)
	}
	return nil
}

func (s *Server) discardAPIKeyRotation(ctx context.Context, cause error) error {
	if err := s.store.WriteQueries().DeleteSetting(context.WithoutCancel(ctx), store.PendingAPIKeyRotationSetting); err != nil {
		return fmt.Errorf("%w (clear pending API key rotation: %v)", cause, err)
	}
	return cause
}

func (host HostConfigResource) rotationSecrets() [4]string {
	return [4]string{host.Password, host.OIDCClientSecret, host.ProxyPassword, host.SSLCertPassword}
}

func (host *HostConfigResource) setRotationSecrets(secrets [4]string) {
	host.Password, host.OIDCClientSecret, host.ProxyPassword, host.SSLCertPassword = secrets[0], secrets[1], secrets[2], secrets[3]
}
