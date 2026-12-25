package server

import (
	"errors"

	"github.com/arcbjorn/a4s/internal/secretfile"
)

// AddSecretFile keeps an encrypted file for the goals that will name it, and returns the
// version they name it by. The server cannot open it.
func (s *Server) AddSecretFile(content []byte) (string, error) {
	if s.files == nil {
		return "", errors.New("this server takes no secret files")
	}
	return s.files.Put(content)
}

// SecretFile returns an encrypted file by its version.
func (s *Server) SecretFile(version string) ([]byte, error) {
	if s.files == nil {
		return nil, errors.New("this server takes no secret files")
	}
	return s.files.Get(version)
}

// SecretFiles is where the encrypted files are, for the executor that sends them to the
// nodes. Nil when this server takes none.
func (s *Server) SecretFiles() *secretfile.Store { return s.files }
