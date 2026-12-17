package config

// QuotaEndpointConfig controls GET /v1/quota, a read-only summary of the
// subscription quota windows of the configured Claude and Codex OAuth
// credentials. It is authenticated with a normal client API key
// (access.api-keys), so it is disabled by default.
type QuotaEndpointConfig struct {
	// Enabled serves the endpoint. When false, GET /v1/quota returns 404.
	Enabled bool `yaml:"enabled" json:"enabled"`
}
