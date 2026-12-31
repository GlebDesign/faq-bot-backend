package config

import (
	"errors"
	"net"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

const (
	DefaultTrialRequests = 25
	DefaultTrialDays     = 14
)

type Config struct {
	AgentCursorKey          []byte
	AuthEnabled             bool
	SupabaseURL             string
	SupabaseKey             string
	AuthOrigin              string
	WidgetFrameOrigin       string
	AuthAllowInsecureHTTP   bool
	DatabaseURL             string
	MigrationsPath          string
	TrialRequests           int
	TrialDays               int
	Environment             string
	ListenAddr              string
	ShutdownTimeout         time.Duration
	AMQPURL                 string
	AMQPResultsExchangeType string
	AMQPDocumentJobsDLQ     string
	DocumentStorage         string
	AIAddress               string
	AIServerName            string
	AITLSDir                string
	AITimeout               time.Duration
	AIWorkerListenAddr      string
	AIWorkerTLSDir          string
	AIWorkerDNSName         string
}

func Load() (Config, error) {
	c := Config{
		Environment:     "development",
		ListenAddr:      "127.0.0.1:8080",
		ShutdownTimeout: 10 * time.Second,
		AITimeout:       5 * time.Second,
		MigrationsPath:  "./migrations",
		TrialRequests:   DefaultTrialRequests,
		TrialDays:       DefaultTrialDays,
	}
	if value, ok := os.LookupEnv("APP_ENV"); ok {
		c.Environment = value
	}
	if c.Environment != "development" && c.Environment != "staging" && c.Environment != "production" {
		return Config{}, errors.New("APP_ENV must be development, staging or production")
	}
	if value, ok := os.LookupEnv("HTTP_LISTEN_ADDR"); ok {
		c.ListenAddr = value
	}
	host, port, err := net.SplitHostPort(c.ListenAddr)
	if err != nil {
		return Config{}, errors.New("HTTP_LISTEN_ADDR must be host:port")
	}
	if host != "" && host != "localhost" && net.ParseIP(host) == nil {
		return Config{}, errors.New("HTTP_LISTEN_ADDR host must be an IP address or localhost")
	}
	n, err := strconv.Atoi(port)
	if err != nil || n < 1 || n > 65535 {
		return Config{}, errors.New("HTTP_LISTEN_ADDR port must be 1..65535")
	}
	if value, ok := os.LookupEnv("HTTP_SHUTDOWN_TIMEOUT"); ok {
		c.ShutdownTimeout, err = time.ParseDuration(value)
		if err != nil || c.ShutdownTimeout <= 0 || c.ShutdownTimeout > time.Minute {
			return Config{}, errors.New("HTTP_SHUTDOWN_TIMEOUT must be a duration greater than 0 and at most 1m")
		}
	}
	c.AMQPURL = os.Getenv("AMQP_URL")
	c.AMQPDocumentJobsDLQ = os.Getenv("AMQP_DOCUMENT_JOBS_DLQ")
	if c.AMQPDocumentJobsDLQ != "" && (c.AMQPURL == "" ||
		c.AMQPDocumentJobsDLQ == "faq.go-job-results" || c.AMQPDocumentJobsDLQ == "faq.go-job-results.dlq") {
		return Config{}, errors.New("AMQP_DOCUMENT_JOBS_DLQ requires AMQP_URL and a separate document work dead-letter queue")
	}
	c.AMQPResultsExchangeType = "direct"
	if kind, ok := os.LookupEnv("AMQP_RESULTS_EXCHANGE_TYPE"); ok {
		if kind != "direct" && kind != "topic" {
			return Config{}, errors.New("AMQP_RESULTS_EXCHANGE_TYPE must be direct or topic")
		}
		c.AMQPResultsExchangeType = kind
	}
	c.AIAddress = os.Getenv("AI_ADDRESS")
	c.AIServerName = os.Getenv("AI_SERVER_NAME")
	c.AITLSDir = os.Getenv("AI_TLS_DIR")
	if value, ok := os.LookupEnv("AI_TIMEOUT"); ok {
		c.AITimeout, err = time.ParseDuration(value)
		if err != nil || c.AITimeout <= 0 || c.AITimeout > 20*time.Second {
			return Config{}, errors.New("AI_TIMEOUT must be a duration greater than 0 and at most 20s")
		}
	}
	if c.AIAddress != "" || c.AIServerName != "" || c.AITLSDir != "" {
		if c.AIAddress == "" || c.AIServerName == "" || c.AITLSDir == "" {
			return Config{}, errors.New("AI_ADDRESS, AI_SERVER_NAME and AI_TLS_DIR must be configured together")
		}
		if _, _, err := net.SplitHostPort(c.AIAddress); err != nil {
			return Config{}, errors.New("AI_ADDRESS must be host:port")
		}
	}
	if value, ok := os.LookupEnv("DATABASE_URL"); ok {
		if value == "" {
			return Config{}, errors.New("DATABASE_URL must not be empty when set")
		}
		c.DatabaseURL = value
	}
	if c.Environment != "development" && c.DatabaseURL == "" {
		return Config{}, errors.New("DATABASE_URL is required outside development")
	}
	if value, ok := os.LookupEnv("MIGRATIONS_PATH"); ok {
		if value == "" {
			return Config{}, errors.New("MIGRATIONS_PATH must not be empty")
		}
		c.MigrationsPath = value
	}
	for _, setting := range []struct {
		name string
		dest *int
	}{{"TRIAL_REQUESTS", &c.TrialRequests}, {"TRIAL_DAYS", &c.TrialDays}} {
		if value, ok := os.LookupEnv(setting.name); ok {
			n, err := strconv.ParseInt(value, 10, 32)
			if err != nil || n <= 0 {
				return Config{}, errors.New(setting.name + " must be a positive 32-bit integer")
			}
			*setting.dest = int(n)
		}
	}
	c.AIWorkerListenAddr = os.Getenv("AI_WORKER_LISTEN_ADDR")
	c.AIWorkerTLSDir = os.Getenv("AI_WORKER_TLS_DIR")
	c.AIWorkerDNSName = os.Getenv("AI_WORKER_DNS_NAME")
	if c.AIWorkerListenAddr != "" || c.AIWorkerTLSDir != "" || c.AIWorkerDNSName != "" {
		if c.AIWorkerListenAddr == "" || c.AIWorkerTLSDir == "" || c.AIWorkerDNSName == "" {
			return Config{}, errors.New("AI_WORKER_LISTEN_ADDR, AI_WORKER_TLS_DIR and AI_WORKER_DNS_NAME must be configured together")
		}
		if _, _, err := net.SplitHostPort(c.AIWorkerListenAddr); err != nil {
			return Config{}, errors.New("AI_WORKER_LISTEN_ADDR must be host:port")
		}
		if strings.ContainsAny(c.AIWorkerDNSName, "* \t\n\r") || net.ParseIP(c.AIWorkerDNSName) != nil {
			return Config{}, errors.New("AI_WORKER_DNS_NAME must be an exact DNS name")
		}
	}
	c.DocumentStorage = os.Getenv("DOCUMENT_STORAGE")
	if c.DocumentStorage != "" && c.DocumentStorage != "postgres" {
		return Config{}, errors.New("DOCUMENT_STORAGE must be postgres or empty")
	}
	if c.TrialDays > 36500 {
		return Config{}, errors.New("TRIAL_DAYS must be at most 36500")
	}
	var urlSet, keySet, originSet bool
	c.SupabaseURL, urlSet = os.LookupEnv("SUPABASE_URL")
	c.SupabaseKey, keySet = os.LookupEnv("SUPABASE_KEY")
	c.AuthOrigin, originSet = os.LookupEnv("AUTH_ORIGIN")
	c.WidgetFrameOrigin = os.Getenv("WIDGET_FRAME_ORIGIN")
	if c.WidgetFrameOrigin == "" {
		c.WidgetFrameOrigin = c.AuthOrigin
	}
	c.AgentCursorKey = []byte(os.Getenv("AGENT_CURSOR_KEY"))
	raw, insecureSet := os.LookupEnv("AUTH_ALLOW_INSECURE_HTTP")
	if insecureSet {
		c.AuthAllowInsecureHTTP, err = strconv.ParseBool(raw)
		if err != nil {
			return Config{}, errors.New("AUTH_ALLOW_INSECURE_HTTP must be a boolean")
		}
	}
	c.AuthEnabled = urlSet || keySet || originSet || insecureSet
	if !c.AuthEnabled {
		return c, nil
	}
	if len(c.AgentCursorKey) < 32 {
		return Config{}, errors.New("AGENT_CURSOR_KEY must contain at least 32 bytes when Auth is enabled")
	}
	if c.SupabaseURL == "" || strings.TrimSpace(c.SupabaseKey) == "" || c.AuthOrigin == "" || c.DatabaseURL == "" {
		return Config{}, errors.New("SUPABASE_URL, SUPABASE_KEY, AUTH_ORIGIN and DATABASE_URL must be configured together")
	}
	if c.AuthAllowInsecureHTTP && c.Environment != "development" {
		return Config{}, errors.New("AUTH_ALLOW_INSECURE_HTTP is only allowed in development")
	}
	for _, item := range []struct {
		key, value string
		origin     bool
	}{{"SUPABASE_URL", c.SupabaseURL, false}, {"AUTH_ORIGIN", c.AuthOrigin, true}, {"WIDGET_FRAME_ORIGIN", c.WidgetFrameOrigin, true}} {
		u, parseErr := url.Parse(item.value)
		if parseErr != nil || u.Host == "" || u.Hostname() == "" || u.User != nil || u.ForceQuery || u.RawQuery != "" || strings.Contains(item.value, "#") || (u.Path != "" && u.Path != "/") || (item.origin && u.Path != "") {
			return Config{}, errors.New(item.key + " must be an origin URL without credentials, path, query or fragment")
		}
		if u.Scheme != "https" {
			ip := net.ParseIP(u.Hostname())
			if !c.AuthAllowInsecureHTTP || u.Scheme != "http" || (u.Hostname() != "localhost" && (ip == nil || !ip.IsLoopback())) {
				return Config{}, errors.New(item.key + " requires HTTPS; local HTTP requires explicit development configuration")
			}
		}
	}
	return c, nil
}
