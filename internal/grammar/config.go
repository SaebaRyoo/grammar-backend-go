package grammar

import (
	"fmt"
	"net"
	"net/url"
	"strconv"
	"strings"

	"github.com/spf13/viper"
)

type Config struct {
	AIConcurrency, AIQueueCapacity                                               int
	ListenAddr, DatabaseDSN, DataRoot, AppURL                                    string
	AllowedOrigins                                                               []string
	SecureCookies                                                                bool
	RetentionDays                                                                int
	DeepSeekKey, DeepSeekBase, DeepSeekModel, OpenAIKey, OpenAIBase, OpenAIModel string
	LogLevel                                                                     string
}

func postgresDSN(v *viper.Viper) (string, error) {
	host := strings.TrimSpace(v.GetString("postgres_host"))
	user := v.GetString("postgres_user")
	password := v.GetString("postgres_password")
	database := v.GetString("postgres_database")
	if host == "" {
		return "", fmt.Errorf("POSTGRES_HOST is required")
	}
	port, err := strconv.ParseUint(v.GetString("postgres_port"), 10, 16)
	if err != nil || port == 0 {
		return "", fmt.Errorf("POSTGRES_PORT must be between 1 and 65535")
	}
	if user == "" {
		return "", fmt.Errorf("POSTGRES_USER is required")
	}
	if password == "" {
		return "", fmt.Errorf("POSTGRES_PASSWORD is required")
	}
	if database == "" {
		return "", fmt.Errorf("POSTGRES_DATABASE is required")
	}
	dsn := url.URL{
		Scheme: "postgresql",
		User:   url.UserPassword(user, password),
		Host:   net.JoinHostPort(host, strconv.FormatUint(port, 10)),
		Path:   "/" + database,
	}
	return dsn.String(), nil
}

// LoadConfig uses environment variables over the optional YAML/JSON/dotenv file.
func LoadConfig(path string) (Config, error) {
	v := viper.New()
	v.SetEnvKeyReplacer(strings.NewReplacer(".", "_"))
	v.AutomaticEnv()
	v.SetDefault("ai_concurrency", defaultAIConcurrency)
	v.SetDefault("ai_queue_capacity", defaultAIQueueCapacity)
	defaults := map[string]any{"api_addr": ":8080", "postgres_port": 5432, "data_root": ".", "app_url": "http://localhost:3001", "question_retention_days": 7, "cors_origins": "", "deepseek_api_key": "", "deepseek_base_url": "https://api.deepseek.com", "deepseek_model": "deepseek-flash", "openai_api_key": "", "openai_base_url": "https://api.openai.com/v1", "openai_model": "gpt-4.1-mini", "log_level": "info"}
	for k, value := range defaults {
		v.SetDefault(k, value)
	}
	if path != "" {
		v.SetConfigFile(path)
		if strings.HasSuffix(path, ".env") || strings.Contains(path, ".env.") || strings.HasSuffix(path, ".env.local") {
			v.SetConfigType("env")
		}
		if err := v.ReadInConfig(); err != nil {
			return Config{}, err
		}
	}
	days := v.GetInt("question_retention_days")
	if days < 1 || days > 3650 {
		return Config{}, fmt.Errorf("QUESTION_RETENTION_DAYS must be 1–3650")
	}
	app := v.GetString("app_url")
	secure := strings.HasPrefix(app, "https://")
	if v.IsSet("cookie_secure") {
		var err error
		secure, err = strconv.ParseBool(v.GetString("cookie_secure"))
		if err != nil {
			return Config{}, fmt.Errorf("COOKIE_SECURE must be true or false")
		}
	}
	origins := []string{app}
	for _, item := range v.GetStringSlice("cors_origins") {
		for _, o := range strings.Split(item, ",") {
			if o = strings.TrimSpace(o); o != "" {
				origins = append(origins, o)
			}
		}
	}
	dsn, err := postgresDSN(v)
	if err != nil {
		return Config{}, err
	}
	c := Config{ListenAddr: v.GetString("api_addr"), DatabaseDSN: dsn, DataRoot: v.GetString("data_root"), AppURL: app, AllowedOrigins: origins, SecureCookies: secure, RetentionDays: days, DeepSeekKey: v.GetString("deepseek_api_key"), DeepSeekBase: v.GetString("deepseek_base_url"), DeepSeekModel: v.GetString("deepseek_model"), OpenAIKey: v.GetString("openai_api_key"), OpenAIBase: v.GetString("openai_base_url"), OpenAIModel: v.GetString("openai_model"), LogLevel: v.GetString("log_level")}
	c.AIConcurrency, c.AIQueueCapacity = v.GetInt("ai_concurrency"), v.GetInt("ai_queue_capacity")
	if c.AIConcurrency < 1 || c.AIConcurrency > 256 || c.AIQueueCapacity < 1 || c.AIQueueCapacity > 10000 {
		return c, fmt.Errorf("AI_CONCURRENCY must be 1–256 and AI_QUEUE_CAPACITY must be 1–10000")
	}
	return c, nil
}
func EnvConfig() (Config, error) { return LoadConfig("") }
