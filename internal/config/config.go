package config

import (
	"bufio"
	"fmt"
	"net"
	"net/url"
	"os"
	"strings"
)

type Config struct {
	Port                       string
	DatabaseURL                string
	BasePath                   string
	FirebaseServiceAccountPath string
}

func Load() (Config, error) {
	loadDotEnv(".env")
	return FromEnv()
}

func FromEnv() (Config, error) {
	port := strings.TrimSpace(os.Getenv("PORT"))
	if port == "" {
		port = "3000"
	}

	dbURL, err := resolveDatabaseURL()
	if err != nil {
		return Config{}, err
	}

	basePath := strings.TrimSpace(os.Getenv("BASE_PATH"))
	if basePath == "" {
		basePath = "/nexa"
	}

	firebasePath := strings.TrimSpace(os.Getenv("FIREBASE_SERVICE_ACCOUNT_PATH"))
	if firebasePath == "" {
		firebasePath = strings.TrimSpace(os.Getenv("GOOGLE_APPLICATION_CREDENTIALS"))
	}

	return Config{
		Port:                       port,
		DatabaseURL:                dbURL,
		BasePath:                   basePath,
		FirebaseServiceAccountPath: firebasePath,
	}, nil
}

func resolveDatabaseURL() (string, error) {
	if direct := strings.TrimSpace(os.Getenv("DATABASE_URL")); direct != "" {
		return direct, nil
	}

	host := strings.TrimSpace(os.Getenv("PGHOST"))
	if host == "" {
		host = "127.0.0.1"
	}
	port := strings.TrimSpace(os.Getenv("PGPORT"))
	if port == "" {
		port = "5432"
	}
	user := strings.TrimSpace(os.Getenv("PGUSER"))
	password := os.Getenv("PGPASSWORD")
	database := strings.TrimSpace(os.Getenv("PGDATABASE"))
	sslMode := strings.TrimSpace(os.Getenv("PGSSLMODE"))
	if sslMode == "" {
		sslMode = "disable"
	}

	if user == "" {
		return "", fmt.Errorf("PGUSER (or DATABASE_URL) is required")
	}
	if database == "" {
		return "", fmt.Errorf("PGDATABASE (or DATABASE_URL) is required")
	}

	u := &url.URL{
		Scheme: "postgres",
		Host:   net.JoinHostPort(host, port),
		Path:   "/" + database,
	}
	if password != "" {
		u.User = url.UserPassword(user, password)
	} else {
		u.User = url.User(user)
	}
	q := u.Query()
	q.Set("sslmode", sslMode)
	u.RawQuery = q.Encode()

	return u.String(), nil
}

func loadDotEnv(path string) {
	f, err := os.Open(path)
	if err != nil {
		return
	}
	defer f.Close()

	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		key, val, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		key = strings.TrimSpace(key)
		val = strings.Trim(strings.TrimSpace(val), `"'`)
		if key != "" && os.Getenv(key) == "" {
			_ = os.Setenv(key, val)
		}
	}
}
