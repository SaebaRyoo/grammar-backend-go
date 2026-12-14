package grammar

import (
	"fmt"
	"github.com/spf13/viper"
	"strconv"
	"strings"
)

type Config struct {
	AIConcurrency, AIQueueCapacity                                               int
	ListenAddr, DatabaseURL, DataRoot, AppURL                                    string
	AllowedOrigins                                                               []string
	SecureCookies                                                                bool
	RetentionDays                                                                int
	DeepSeekKey, DeepSeekBase, DeepSeekModel, OpenAIKey, OpenAIBase, OpenAIModel string
	LogLevel                                                                     string
}

// LoadConfig uses environment variables over the optional YAML/JSON/dotenv file.
func LoadConfig(path string) (Config, error) {
	v := viper.New()
	v.SetEnvKeyReplacer(strings.NewReplacer(".", "_"))
	v.AutomaticEnv()
	v.SetDefault("ai_concurrency", defaultAIConcurrency)
	v.SetDefault("ai_queue_capacity", defaultAIQueueCapacity)
	defaults := map[string]any{"api_addr": ":8080", "database_url": "", "data_root": ".", "app_url": "http://localhost:3001", "question_retention_days": 7, "cors_origins": "", "deepseek_api_key": "", "deepseek_base_url": "https://api.deepseek.com", "deepseek_model": "deepseek-flash", "openai_api_key": "", "openai_base_url": "https://api.openai.com/v1", "openai_model": "gpt-4.1-mini", "log_level": "info"}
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
	c := Config{ListenAddr: v.GetString("api_addr"), DatabaseURL: v.GetString("database_url"), DataRoot: v.GetString("data_root"), AppURL: app, AllowedOrigins: origins, SecureCookies: secure, RetentionDays: days, DeepSeekKey: v.GetString("deepseek_api_key"), DeepSeekBase: v.GetString("deepseek_base_url"), DeepSeekModel: v.GetString("deepseek_model"), OpenAIKey: v.GetString("openai_api_key"), OpenAIBase: v.GetString("openai_base_url"), OpenAIModel: v.GetString("openai_model"), LogLevel: v.GetString("log_level")}
	c.AIConcurrency, c.AIQueueCapacity = v.GetInt("ai_concurrency"), v.GetInt("ai_queue_capacity")
	if c.AIConcurrency < 1 || c.AIConcurrency > 256 || c.AIQueueCapacity < 1 || c.AIQueueCapacity > 10000 {
		return c, fmt.Errorf("AI_CONCURRENCY must be 1–256 and AI_QUEUE_CAPACITY must be 1–10000")
	}
	if c.DatabaseURL == "" {
		return c, fmt.Errorf("DATABASE_URL is required for the Go API")
	}
	return c, nil
}
func EnvConfig() (Config, error) { return LoadConfig("") }
