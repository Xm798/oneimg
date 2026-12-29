package config

import (
	"errors"
	"os"
	"path/filepath"

	"github.com/joho/godotenv"
)

func (c *Config) DatabaseType() string {
	if c.DBType == "" {
		return "sqlite"
	}
	return c.DBType
}

func (c *Config) StateDirectory() string {
	if c.StateDir != "" {
		return c.StateDir
	}
	if c.DatabaseType() == "sqlite" && c.SqlitePath != "" {
		return filepath.Dir(c.SqlitePath)
	}
	return "./data"
}

func (c *Config) validateDatabase() error {
	if c.DBType != "sqlite" && c.DBType != "postgres" {
		return errors.New("DB_TYPE must be sqlite or postgres")
	}
	if c.DBType == "postgres" && c.DatabaseURL == "" {
		return errors.New("DATABASE_URL is required for postgres")
	}
	if c.DBMaxOpenConns <= 0 {
		return errors.New("DB_MAX_OPEN_CONNS must be positive")
	}
	if c.DBMaxIdleConns < 0 {
		return errors.New("DB_MAX_IDLE_CONNS must not be negative")
	}
	if c.DBMaxIdleConns > c.DBMaxOpenConns {
		return errors.New("DB_MAX_IDLE_CONNS exceeds DB_MAX_OPEN_CONNS")
	}
	if c.DBConnMaxLifetime <= 0 {
		return errors.New("DB_CONN_MAX_LIFETIME must be a positive duration")
	}
	if c.DBConnMaxIdleTime <= 0 {
		return errors.New("DB_CONN_MAX_IDLE_TIME must be a positive duration")
	}
	return nil
}

func loadExistingEnv() error {
	path := envFilePath()
	if _, err := os.Stat(path); err == nil {
		if err := godotenv.Load(path); err != nil {
			return errors.New("cannot load existing environment file")
		}
	} else if !os.IsNotExist(err) {
		return errors.New("cannot inspect environment file")
	}
	return nil
}

// LoadServerPort resolves the listening port without creating files or secrets.
func LoadServerPort() (string, error) {
	if err := loadExistingEnv(); err != nil {
		return "", err
	}
	return serverPort(), nil
}

// LoadMigration reads existing configuration without creating files or secrets.
func LoadMigration() (*Config, error) {
	if err := loadExistingEnv(); err != nil {
		return nil, err
	}
	c, err := parseEnvironment()
	if err != nil {
		return nil, err
	}
	if err := c.validateDatabase(); err != nil {
		return nil, err
	}
	// The command always imports SQLite into PostgreSQL. An existing SQLite
	// deployment's DB_TYPE must not need changing merely to run preflight.
	c.DBType = "postgres"
	if c.DatabaseURL == "" {
		return nil, errors.New("DATABASE_URL is required for db-migrate")
	}
	return c, nil
}
