package connections

import (
	"context"
	"fmt"
	"uuid"

	"analytic_mcp/internal/crypto"
)

// Service is the application-facing API for connections. Transport layers call it;
// it never returns plaintext credentials.
type Service struct {
	repo    *Repository
	manager *Manager
	sealer  *crypto.Sealer
	guard   *Guard
}

// NewService wires a Service.
func NewService(repo *Repository, manager *Manager, sealer *crypto.Sealer, guard *Guard) *Service {
	return &Service{repo: repo, manager: manager, sealer: sealer, guard: guard}
}

// Register validates the settings, checks the destination, proves the database accepts
// the credentials, and only then stores the connection. On any failure nothing is saved.
func (s *Service) Register(ctx context.Context, orgID string, in DatabaseConfig) (Connection, error) {
	if !validUUID(orgID) {
		return Connection{}, ErrNotFound
	}
	in = in.Normalize()
	if err := in.Validate(); err != nil {
		return Connection{}, err
	}
	if err := s.guard.CheckHost(ctx, in.Host); err != nil {
		return Connection{}, err
	}
	if err := s.manager.Probe(ctx, in); err != nil {
		return Connection{}, err
	}

	id := uuid.NewV4().String()
	sealed, err := s.sealer.Seal([]byte(in.Password), []byte(id))
	if err != nil {
		return Connection{}, fmt.Errorf("sealing credentials: %w", err)
	}
	return s.repo.Insert(ctx, Connection{
		ID:             id,
		OrganizationID: orgID,
		Name:           in.Name,
		Engine:         EnginePostgres,
		Host:           in.Host,
		Port:           in.Port,
		Database:       in.Database,
		Username:       in.Username,
		SSLMode:        in.SSLMode,
	}, sealed)
}

// Get returns one connection of the organization.
func (s *Service) Get(ctx context.Context, orgID, id string) (Connection, error) {
	c, _, err := s.repo.GetForOrg(ctx, orgID, id)
	return c, err
}

// List returns the organization's connections, including revoked ones.
func (s *Service) List(ctx context.Context, orgID string) ([]Connection, error) {
	return s.repo.ListForOrg(ctx, orgID)
}

// Test checks that a registered, active connection is reachable right now.
func (s *Service) Test(ctx context.Context, orgID, id string) error {
	return s.manager.Validate(ctx, orgID, id)
}

// Revoke disables a connection and closes its pool on this replica. Other replicas
// stop using it on their next call, because Manager.DB re-checks status every time.
func (s *Service) Revoke(ctx context.Context, orgID, id string) error {
	if err := s.repo.Revoke(ctx, orgID, id); err != nil {
		return err
	}
	return s.manager.Close(id)
}
