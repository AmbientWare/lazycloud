package storage

import (
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/google/uuid"
)

func SetOrphanAge(s *Storage, age time.Duration) { s.orphanAge = age }

func ConnectionCredentials(s *Storage, connection uuid.UUID) aws.CredentialsProvider {
	return s.connectionCredentials(connection)
}

// PassAccountRecheck ends every connected account's accountRecheck.
func PassAccountRecheck(s *Storage) {
	s.kept.Lock()
	defer s.kept.Unlock()
	for _, c := range s.kept.credentials {
		c.signing.Invalidate()
	}
}
