// Package config validates the versioned JSONC configuration for all entry points.
package config

type Setup struct {
	LockTimeoutMs        int `json:"lockTimeoutMs"`
	LockPollIntervalMs   int `json:"lockPollIntervalMs"`
	ServiceWaitTimeoutMs int `json:"serviceWaitTimeoutMs"`
}

type HTTPStatus struct {
	DNSTimeoutMs       int `json:"dnsTimeoutMs"`
	ReadTimeoutMs      int `json:"readTimeoutMs"`
	HeadersTimeoutMs   int `json:"headersTimeoutMs"`
	RequestTimeoutMs   int `json:"requestTimeoutMs"`
	KeepAliveTimeoutMs int `json:"keepAliveTimeoutMs"`
}

type Recovery struct {
	Automatic bool `json:"automatic"`
}

type ServerUpdates struct {
	IntervalHours int `json:"intervalHours"`
	MinRatio      int `json:"minRatio"`
}

type VPN struct {
	Enabled       bool          `json:"enabled"`
	Provider      string        `json:"provider"`
	Countries     []string      `json:"countries"`
	Regions       []string      `json:"regions"`
	Cities        []string      `json:"cities"`
	Names         []string      `json:"names"`
	Hostnames     []string      `json:"hostnames"`
	Recovery      Recovery      `json:"recovery"`
	ServerUpdates ServerUpdates `json:"serverUpdates"`
}

type VPNs struct {
	Browser VPN `json:"browser"`
	HTTP    VPN `json:"http"`
}

type HTTP struct {
	RequestTimeoutMs   int `json:"requestTimeoutMs"`
	HeadersTimeoutMs   int `json:"headersTimeoutMs"`
	KeepAliveTimeoutMs int `json:"keepAliveTimeoutMs"`
	ControlTimeoutMs   int `json:"controlTimeoutMs"`
	ShutdownTimeoutMs  int `json:"shutdownTimeoutMs"`
}

type Rotation struct {
	Enabled                 bool `json:"enabled"`
	CycleTimeoutMs          int  `json:"cycleTimeoutMs"`
	TunnelSettleMs          int  `json:"tunnelSettleMs"`
	MaxReselections         int  `json:"maxReselections"`
	MaxOriginRecoveryCycles int  `json:"maxOriginRecoveryCycles"`
	OriginFailureCooldownMs int  `json:"originFailureCooldownMs"`
	ReconnectTimeoutMs      int  `json:"reconnectTimeoutMs"`
	PollIntervalMs          int  `json:"pollIntervalMs"`
	ReselectionDelayMs      int  `json:"reselectionDelayMs"`
	BackoffMs               int  `json:"backoffMs"`
	CooldownMs              int  `json:"cooldownMs"`
	RejectedExitRetentionMs int  `json:"rejectedExitRetentionMs"`
	ControlTimeoutMs        int  `json:"controlTimeoutMs"`
}

type Updates struct {
	Enabled                bool   `json:"enabled"`
	Automatic              bool   `json:"automatic"`
	OnFirstStart           bool   `json:"onFirstStart"`
	WindowMs               int    `json:"windowMs"`
	InterruptionMs         int    `json:"interruptionMs"`
	DownloadTimeoutMs      int    `json:"downloadTimeoutMs"`
	DrainTimeoutMs         int    `json:"drainTimeoutMs"`
	CompatibilityTimeoutMs int    `json:"compatibilityTimeoutMs"`
	RollbackTimeoutMs      int    `json:"rollbackTimeoutMs"`
	PollIntervalMs         int    `json:"pollIntervalMs"`
	Weekday                int    `json:"weekday"`
	Time                   string `json:"time"`
	Timezone               string `json:"timezone"`
}

type Browser struct {
	LaunchTimeoutMs      int      `json:"launchTimeoutMs"`
	ProtocolTimeoutMs    int      `json:"protocolTimeoutMs"`
	CloseTimeoutMs       int      `json:"closeTimeoutMs"`
	WindowTimeoutMs      int      `json:"windowTimeoutMs"`
	DocumentTimeoutMs    int      `json:"documentTimeoutMs"`
	NetworkIdleTimeMs    int      `json:"networkIdleTimeMs"`
	RetryDelayMs         int      `json:"retryDelayMs"`
	MaxRetryDelayMs      int      `json:"maxRetryDelayMs"`
	Headless             bool     `json:"headless"`
	SoftwareRendering    bool     `json:"softwareRendering"`
	OS                   string   `json:"os"`
	ExecutablePath       string   `json:"executablePath"`
	BlockedResourceTypes []string `json:"blockedResourceTypes"`
	NetworkIdleTimeoutMs int      `json:"networkIdleTimeoutMs"`
	MaxContexts          int      `json:"maxContexts"`
}

type Verification struct {
	HealthTimeoutMs   int      `json:"healthTimeoutMs"`
	LookupTimeoutMs   int      `json:"lookupTimeoutMs"`
	MetadataTimeoutMs int      `json:"metadataTimeoutMs"`
	DeniedCooldownMs  int      `json:"deniedCooldownMs"`
	StatusIntervalMs  int      `json:"statusIntervalMs"`
	ExpectedIPs       []string `json:"expectedIps"`
	ForbiddenIPs      []string `json:"forbiddenIps"`
	CacheMs           int      `json:"cacheMs"`
}

type Metadata struct {
	HealthIntervalMs   int `json:"healthIntervalMs"`
	RecoveryDelayMs    int `json:"recoveryDelayMs"`
	RevalidateMs       int `json:"revalidateMs"`
	MaxAgeMs           int `json:"maxAgeMs"`
	RequestTimeoutMs   int `json:"requestTimeoutMs"`
	RetryInitialMs     int `json:"retryInitialMs"`
	RetryMaxMs         int `json:"retryMaxMs"`
	IpifyIntervalMs    int `json:"ipifyIntervalMs"`
	IfconfigIntervalMs int `json:"ifconfigIntervalMs"`
}

type Chromler struct {
	CrawlDeadlineMs       int          `json:"crawlDeadlineMs"`
	NavigationTimeoutMs   int          `json:"navigationTimeoutMs"`
	MaxRequestTimeoutMs   int          `json:"maxRequestTimeoutMs"`
	ProcessingAllowanceMs int          `json:"processingAllowanceMs"`
	MaxNavigationAttempts int          `json:"maxNavigationAttempts"`
	SchedulerIntervalMs   int          `json:"schedulerIntervalMs"`
	QueueFullRetryMs      int          `json:"queueFullRetryMs"`
	RateLimitCooldownMs   int          `json:"rateLimitCooldownMs"`
	ChallengeCooldownMs   int          `json:"challengeCooldownMs"`
	HTTP                  HTTP         `json:"http"`
	VPNRotation           Rotation     `json:"vpnRotation"`
	BrowserUpdates        Updates      `json:"browserUpdates"`
	Browser               Browser      `json:"browser"`
	MinIntervalMs         int          `json:"minIntervalMs"`
	MaxQueue              int          `json:"maxQueue"`
	QueueTimeoutMs        int          `json:"queueTimeoutMs"`
	MaxJobsPerBrowser     int          `json:"maxJobsPerBrowser"`
	StatePath             string       `json:"statePath"`
	ExitVerification      Verification `json:"exitVerification"`
	VPNMetadata           Metadata     `json:"vpnMetadata"`
}

type Debug struct {
	CreepjsTimeoutMs   int  `json:"creepjsTimeoutMs"`
	SannysoftTimeoutMs int  `json:"sannysoftTimeoutMs"`
	HTTPTimeoutMs      int  `json:"httpTimeoutMs"`
	DemandRetentionMs  int  `json:"demandRetentionMs"`
	Enabled            bool `json:"enabled"`
	PollIntervalMs     int  `json:"pollIntervalMs"`
}

type Config struct {
	Version    int        `json:"version"`
	Setup      Setup      `json:"setup"`
	HTTPStatus HTTPStatus `json:"httpStatus"`
	VPNs       VPNs       `json:"vpns"`
	Chromler   Chromler   `json:"chromler"`
	Debug      Debug      `json:"debug"`
}
