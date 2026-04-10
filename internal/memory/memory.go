// Package memory provides SQLite-backed persistent storage for the autopilot
// agent. It stores conversation history (with pruning), user facts as key-value
// pairs the agent learns over time, and per-module state.
package memory

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"time"

	_ "github.com/mattn/go-sqlite3"
)

// Message represents a single conversation turn.
type Message struct {
	ID        int64
	Role      string
	Content   string
	CreatedAt time.Time
}

// Store is the persistent memory backend backed by SQLite.
type Store struct {
	db *sql.DB
}

// Open creates or opens a SQLite database at the given path and initializes
// the schema. Parent directories are created if they don't exist.
func Open(path string) (*Store, error) {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("memory: create dir %s: %w", dir, err)
	}

	db, err := sql.Open("sqlite3", path+"?_journal_mode=WAL&_busy_timeout=5000")
	if err != nil {
		return nil, fmt.Errorf("memory: open db: %w", err)
	}

	if err := db.Ping(); err != nil {
		db.Close()
		return nil, fmt.Errorf("memory: ping db: %w", err)
	}

	s := &Store{db: db}
	if err := s.migrate(); err != nil {
		db.Close()
		return nil, fmt.Errorf("memory: migrate: %w", err)
	}

	return s, nil
}

// Close closes the underlying database connection.
func (s *Store) Close() error {
	return s.db.Close()
}

// migrate creates tables if they don't exist.
func (s *Store) migrate() error {
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS messages (
			id         INTEGER PRIMARY KEY AUTOINCREMENT,
			role       TEXT NOT NULL,
			content    TEXT NOT NULL,
			created_at DATETIME DEFAULT CURRENT_TIMESTAMP
		)`,
		`CREATE TABLE IF NOT EXISTS facts (
			key        TEXT PRIMARY KEY,
			value      TEXT NOT NULL,
			updated_at DATETIME DEFAULT CURRENT_TIMESTAMP
		)`,
		`CREATE TABLE IF NOT EXISTS module_state (
			module     TEXT NOT NULL,
			key        TEXT NOT NULL,
			value      TEXT NOT NULL,
			updated_at DATETIME DEFAULT CURRENT_TIMESTAMP,
			PRIMARY KEY (module, key)
		)`,
		`CREATE INDEX IF NOT EXISTS idx_messages_created ON messages(created_at)`,
	}

	for _, stmt := range stmts {
		if _, err := s.db.Exec(stmt); err != nil {
			return fmt.Errorf("exec %q: %w", stmt[:40], err)
		}
	}
	return nil
}

// AddMessage stores a conversation message with the given role and content.
func (s *Store) AddMessage(role, content string) error {
	_, err := s.db.Exec(
		`INSERT INTO messages (role, content) VALUES (?, ?)`,
		role, content,
	)
	if err != nil {
		return fmt.Errorf("memory: add message: %w", err)
	}
	return nil
}

// RecentMessages returns the most recent n messages ordered oldest-first.
func (s *Store) RecentMessages(n int) ([]Message, error) {
	rows, err := s.db.Query(
		`SELECT id, role, content, created_at FROM messages ORDER BY id DESC LIMIT ?`,
		n,
	)
	if err != nil {
		return nil, fmt.Errorf("memory: recent messages: %w", err)
	}
	defer rows.Close()

	var msgs []Message
	for rows.Next() {
		var m Message
		if err := rows.Scan(&m.ID, &m.Role, &m.Content, &m.CreatedAt); err != nil {
			return nil, fmt.Errorf("memory: scan message: %w", err)
		}
		msgs = append(msgs, m)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("memory: iterate messages: %w", err)
	}

	// Reverse so oldest comes first (natural conversation order).
	for i, j := 0, len(msgs)-1; i < j; i, j = i+1, j-1 {
		msgs[i], msgs[j] = msgs[j], msgs[i]
	}

	return msgs, nil
}

// PruneMessages deletes all but the most recent n messages.
func (s *Store) PruneMessages(keep int) (int64, error) {
	res, err := s.db.Exec(
		`DELETE FROM messages WHERE id NOT IN (
			SELECT id FROM messages ORDER BY id DESC LIMIT ?
		)`, keep,
	)
	if err != nil {
		return 0, fmt.Errorf("memory: prune messages: %w", err)
	}
	return res.RowsAffected()
}

// SetFact upserts a user fact. Facts are things the agent learns about the
// user over time — name, preferences, habits, goals.
func (s *Store) SetFact(key, value string) error {
	_, err := s.db.Exec(
		`INSERT INTO facts (key, value, updated_at) VALUES (?, ?, CURRENT_TIMESTAMP)
		 ON CONFLICT(key) DO UPDATE SET value = excluded.value, updated_at = CURRENT_TIMESTAMP`,
		key, value,
	)
	if err != nil {
		return fmt.Errorf("memory: set fact %q: %w", key, err)
	}
	return nil
}

// GetFact retrieves a single fact by key. Returns empty string and nil error
// if the key doesn't exist.
func (s *Store) GetFact(key string) (string, error) {
	var value string
	err := s.db.QueryRow(`SELECT value FROM facts WHERE key = ?`, key).Scan(&value)
	if err == sql.ErrNoRows {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("memory: get fact %q: %w", key, err)
	}
	return value, nil
}

// AllFacts returns every stored fact as a key-value map.
func (s *Store) AllFacts() (map[string]string, error) {
	rows, err := s.db.Query(`SELECT key, value FROM facts ORDER BY key`)
	if err != nil {
		return nil, fmt.Errorf("memory: all facts: %w", err)
	}
	defer rows.Close()

	facts := make(map[string]string)
	for rows.Next() {
		var k, v string
		if err := rows.Scan(&k, &v); err != nil {
			return nil, fmt.Errorf("memory: scan fact: %w", err)
		}
		facts[k] = v
	}
	return facts, rows.Err()
}

// SetModuleState persists a key-value pair scoped to a specific module.
func (s *Store) SetModuleState(module, key, value string) error {
	_, err := s.db.Exec(
		`INSERT INTO module_state (module, key, value, updated_at) VALUES (?, ?, ?, CURRENT_TIMESTAMP)
		 ON CONFLICT(module, key) DO UPDATE SET value = excluded.value, updated_at = CURRENT_TIMESTAMP`,
		module, key, value,
	)
	if err != nil {
		return fmt.Errorf("memory: set module state %s/%s: %w", module, key, err)
	}
	return nil
}

// GetModuleState retrieves a module-scoped value. Returns empty string and nil
// error if the key doesn't exist.
func (s *Store) GetModuleState(module, key string) (string, error) {
	var value string
	err := s.db.QueryRow(
		`SELECT value FROM module_state WHERE module = ? AND key = ?`,
		module, key,
	).Scan(&value)
	if err == sql.ErrNoRows {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("memory: get module state %s/%s: %w", module, key, err)
	}
	return value, nil
}
