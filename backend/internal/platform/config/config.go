// Package config 读取并校验运行配置。
//
// 配置分三层：结构体默认值 → YAML 文件 → DEVMASTER_* 环境变量。
// 环境变量优先级最高，因为容器/CI 里改一个值不该要求改文件。
package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

const (
	EnvDevelopment = "development"
	EnvTest        = "test"
	EnvProduction  = "production"
)

type Config struct {
	Environment  string                `yaml:"environment"`
	Server       ServerConfig          `yaml:"server"`
	Database     DatabaseConfig        `yaml:"database"`
	Logging      LoggingConfig         `yaml:"logging"`
	Auth         AuthConfig            `yaml:"auth"`
	NATS         NATSConfig            `yaml:"nats"`
	Temporal     TemporalConfig        `yaml:"temporal"`
	Outbox       OutboxConfig          `yaml:"outbox"`
	Approver     ApproverConfig        `yaml:"approver"`
	Gitea        GiteaConfig           `yaml:"gitea"`
	Notify       NotifyConfig          `yaml:"notify"`
	Artifact     ArtifactConfig        `yaml:"artifact"`
	Platform     PlatformConfig        `yaml:"platform"`
	Subjects     SubjectRegistryConfig `yaml:"subject_registry"`
	Chamber      ChamberConfig         `yaml:"chamber"`
	Integrations IntegrationConfig     `yaml:"integrations"`
	// Suite 是套件（suite/）契约生产配置（当前 = C-C 劳务双发）。
	Suite SuiteConfig `yaml:"suite"`
}

type ServerConfig struct {
	GRPCAddress     string        `yaml:"grpc_address"`
	HTTPAddress     string        `yaml:"http_address"`
	ShutdownTimeout time.Duration `yaml:"shutdown_timeout"`
	HealthTimeout   time.Duration `yaml:"health_timeout"`
}

type DatabaseConfig struct {
	Host     string `yaml:"host"`
	Port     int    `yaml:"port"`
	Name     string `yaml:"name"`
	User     string `yaml:"user"`
	Password string `yaml:"password"`
	SSLMode  string `yaml:"ssl_mode"`
	// P2 起按用途拆 DSN；为空时回退到上面的单库配置（本地/兼容）。
	RuntimeURL      string        `yaml:"runtime_url"`
	ControlURL      string        `yaml:"control_url"`
	RelayURL        string        `yaml:"relay_url"`
	MaxOpenConns    int           `yaml:"max_open_conns"`
	MaxIdleConns    int           `yaml:"max_idle_conns"`
	ConnMaxLifetime time.Duration `yaml:"conn_max_lifetime"`
}

func (c DatabaseConfig) RuntimeDSN() string {
	if strings.TrimSpace(c.RuntimeURL) != "" {
		return c.RuntimeURL
	}
	return c.DSN()
}

func (c DatabaseConfig) ControlDSN() string {
	if strings.TrimSpace(c.ControlURL) != "" {
		return c.ControlURL
	}
	return c.DSN()
}

func (c DatabaseConfig) RelayDSN() string {
	if strings.TrimSpace(c.RelayURL) != "" {
		return c.RelayURL
	}
	return c.DSN()
}

type LoggingConfig struct {
	Level  string `yaml:"level"`
	Format string `yaml:"format"` // text / json
}

type AuthIssuerConfig struct {
	Issuer   string `yaml:"issuer"`
	Audience string `yaml:"audience"`
	// Organizations=true 表示该 issuer 用 Keycloak Organizations 的
	// organization claim（alias → {id}），而不是 legacy org_ids。
	Organizations bool `yaml:"organizations"`
	// Legacy 仅用于迁移期识别 devmaster realm 的 org_ids 声明。
	Legacy bool `yaml:"legacy"`
}

type AuthConfig struct {
	// Enabled=false 只允许在 development/test 下使用：拦截器注入 demo 主体。
	// 生产环境启动即拒绝 —— 否则"忘记开鉴权"会变成一个静默的越权入口。
	Enabled  bool   `yaml:"enabled"`
	Issuer   string `yaml:"issuer"`
	Audience string `yaml:"audience"`
	// Issuers 是 P1 起的签发方列表。为空时回退到 Issuer/Audience 单签发方，
	// 保证本地与既有部署不受影响。
	Issuers            []AuthIssuerConfig `yaml:"issuers"`
	DemoSubject        string             `yaml:"demo_subject"`
	DemoOrganizationID string             `yaml:"demo_organization_id"`
	DemoRoles          []string           `yaml:"demo_roles"`
	// ClientAllowlists 按客户端（token 的 azp）限定可调方法的全集：名单内的客户端
	// 只能调列出的方法，不在名单的客户端不受影响。给只读接入方用——例如 Business
	// Graph Gateway 的 graph-ui，它的人员令牌带 devmaster 受众，但不该因此能调业务
	// 读写 RPC。环境变量 DEVMASTER_AUTH_CLIENT_ALLOWLISTS 接受同形状的 JSON。
	ClientAllowlists map[string][]string `yaml:"client_allowlists"`
}

// EffectiveIssuers 返回实际生效的签发方列表；单 issuer 配置视为 legacy。
func (c AuthConfig) EffectiveIssuers() []AuthIssuerConfig {
	if len(c.Issuers) > 0 {
		return c.Issuers
	}
	if strings.TrimSpace(c.Issuer) != "" {
		return []AuthIssuerConfig{{Issuer: c.Issuer, Audience: c.Audience, Legacy: true}}
	}
	return nil
}

// PrimaryIssuer 是迁移期给 subject-registry 等单 issuer 调用方用的默认值。
// 请求路径上必须使用 token 的实际 issuer，不能用它替代。
func (c AuthConfig) PrimaryIssuer() string {
	issuers := c.EffectiveIssuers()
	if len(issuers) == 0 {
		return ""
	}
	return issuers[0].Issuer
}

// PlatformConfig 是 Cloud Pivot 平台面监听器。Addr 为空时不挂载。
type PlatformConfig struct {
	Addr        string `yaml:"addr"`
	Token       string `yaml:"token"`
	TLSCertFile string `yaml:"tls_cert_file"`
	TLSKeyFile  string `yaml:"tls_key_file"`
	ExportDir   string `yaml:"export_dir"`
}

type NATSConfig struct {
	URL           string `yaml:"url"`
	Stream        string `yaml:"stream"`
	SubjectPrefix string `yaml:"subject_prefix"`
	// ReadOnly 表示流不归本服务管（只校验存在，不改写配置）。
	ReadOnly bool `yaml:"read_only"`
}

// SuiteConfig 是套件契约生产配置。当前只有 C-C 劳务双发：
//   - CompanyRef：labor 信封的组织 code（PPM labor_company_org 显式登记的
//     映射键；devmaster 没有组织 code 主数据，归部署配置）；
//   - NATS：labor.> 双流（LABOR_EVENTS 归平台/PPM 消费方持有，本仓只读校验）。
type SuiteConfig struct {
	CompanyRef string     `yaml:"company_ref"`
	NATS       NATSConfig `yaml:"nats"`
}

type TemporalConfig struct {
	HostPort  string `yaml:"host_port"`
	Namespace string `yaml:"namespace"`
	TaskQueue string `yaml:"task_queue"`
}

type OutboxConfig struct {
	BatchSize    int           `yaml:"batch_size"`
	PollInterval time.Duration `yaml:"poll_interval"`
	MaxAttempts  int           `yaml:"max_attempts"`
	BaseBackoff  time.Duration `yaml:"base_backoff"`
	MaxBackoff   time.Duration `yaml:"max_backoff"`
}

type ApproverConfig struct {
	BaseURL      string        `yaml:"base_url"`
	TenantID     string        `yaml:"tenant_id"`
	ServiceUser  string        `yaml:"service_user"`
	ApproverUser string        `yaml:"approver_user"`
	ProcessKey   string        `yaml:"process_key"`
	PollInterval time.Duration `yaml:"poll_interval"`
	PollTimeout  time.Duration `yaml:"poll_timeout"`
}

type GiteaConfig struct {
	BaseURL       string `yaml:"base_url"`
	Token         string `yaml:"token"`
	Owner         string `yaml:"owner"`
	Repo          string `yaml:"repo"`
	WebhookSecret string `yaml:"webhook_secret"`
	// OrganizationID 是 webhook 的归属组织：Gitea 的 payload 不带租户信息。
	OrganizationID string `yaml:"organization_id"`
}

type NotifyConfig struct {
	Enabled     bool   `yaml:"enabled"`
	NATSURL     string `yaml:"nats_url"`
	Tenant      string `yaml:"tenant"`
	RecipientID string `yaml:"recipient_id"`
	// ApprovalReminderAfter 是待审批催办阈值：审批等待超过它就发一次提醒。
	// 必须小于 approver.poll_timeout，否则到点先超时、提醒永远发不出来。
	ApprovalReminderAfter time.Duration `yaml:"approval_reminder_after"`
}

// ArtifactConfig 是 artifact（内容与证据仓）的接入参数。
//
// Enabled=false 时发布链跳过存证并把 evidence_ref 留空——这是本地没有
// artifact 时的显式降级，不是默认值：生产必须开启（Validate 会拒）。
type ArtifactConfig struct {
	Enabled          bool          `yaml:"enabled"`
	Address          string        `yaml:"address"`
	Issuer           string        `yaml:"issuer"`
	TokenURL         string        `yaml:"token_url"`
	ClientID         string        `yaml:"client_id"`
	ClientSecret     string        `yaml:"client_secret"`
	TenantID         string        `yaml:"tenant_id"`
	OrganizationID   string        `yaml:"organization_id"`
	Namespace        string        `yaml:"namespace"`
	TestReportType   string        `yaml:"test_report_type"`
	ReleaseNotesType string        `yaml:"release_notes_type"`
	Timeout          time.Duration `yaml:"timeout"`
	TLS              bool          `yaml:"tls"`
}

// SubjectRegistryConfig 是主体目录（subject-registry）的接入参数。
//
// 与 artifact 不同，这里 enabled=false 不需要在生产拒绝启动：主体目录只影响
// 「催办发给谁」这个路由优化，未接入时降级到角色收件箱，通知照发。把它设成
// 生产必需项会把一个旁路依赖变成发布链的单点。
type SubjectRegistryConfig struct {
	Enabled      bool          `yaml:"enabled"`
	Address      string        `yaml:"address"`
	ServiceToken string        `yaml:"service_token"`
	Timeout      time.Duration `yaml:"timeout"`
}

// ChamberConfig 是商会协作网络（chamber）的诊断接入参数。
//
// 这是**旁路**配置：未配置时商会诊断整体关闭，业务照常。配置了但配不全会让
// New 直接报错，而不是每次诊断都静默给出"未知"——半配比不配更难排查。
//
// TenantID 是 chamber 侧的租户 UUID（Cloud Pivot 开户回执里的产品租户），
// 会作为 x-expected-tenant-id 发出去供服务端核对凭据绑定；它不是本仓的
// organizations.id。
type ChamberConfig struct {
	Enabled      bool          `yaml:"enabled"`
	Address      string        `yaml:"address"`
	TokenURL     string        `yaml:"token_url"`
	ClientID     string        `yaml:"client_id"`
	ClientSecret string        `yaml:"client_secret"`
	TenantID     string        `yaml:"tenant_id"`
	Timeout      time.Duration `yaml:"timeout"`
	TLS          bool          `yaml:"tls"`
}

type IntegrationConfig struct {
	// BFFSharedSecret 是 Next.js BFF 的签名密钥。M0 的只读控制台面不经过它，
	// 但保留配置位，M1 接入写操作时不再改配置结构。
	BFFSharedSecret string `yaml:"bff_shared_secret"`
}

// Default 返回一套可本地直接跑起来的默认值。
func Default() Config {
	return Config{
		Environment: EnvDevelopment,
		Server: ServerConfig{
			GRPCAddress:     "127.0.0.1:50091",
			HTTPAddress:     "127.0.0.1:8291",
			ShutdownTimeout: 15 * time.Second,
			HealthTimeout:   2 * time.Second,
		},
		Database: DatabaseConfig{
			Host:            "127.0.0.1",
			Port:            5432,
			Name:            "devmaster_dev",
			User:            "devmaster_app",
			SSLMode:         "disable",
			MaxOpenConns:    20,
			MaxIdleConns:    5,
			ConnMaxLifetime: 30 * time.Minute,
		},
		Logging: LoggingConfig{Level: "info", Format: "text"},
		Auth: AuthConfig{
			Enabled:            false,
			Issuer:             "http://127.0.0.1:18281/realms/devmaster",
			Audience:           "devmaster-service",
			DemoSubject:        "local-dev",
			DemoOrganizationID: "00000000-0000-0000-0000-000000000001",
			DemoRoles:          []string{"DEV_ADMIN", "DEV_LEAD", "DEV_MEMBER", "DEV_VIEWER", "RELEASE_APPROVER"},
		},
		NATS: NATSConfig{
			URL:           "nats://127.0.0.1:4222",
			Stream:        "DEVMASTER_EVENTS",
			SubjectPrefix: "dev",
			ReadOnly:      true,
		},
		Suite: SuiteConfig{
			// 本地默认对齐 PPM labor_company_org 的种子映射（C001 → 演示组织）。
			CompanyRef: "C001",
			NATS: NATSConfig{
				URL:           "nats://127.0.0.1:4222",
				Stream:        "LABOR_EVENTS",
				SubjectPrefix: "labor",
				ReadOnly:      true,
			},
		},
		Temporal: TemporalConfig{
			HostPort:  "127.0.0.1:7233",
			Namespace: "devmaster",
			TaskQueue: "devmaster-maintenance",
		},
		Outbox: OutboxConfig{
			BatchSize:    100,
			PollInterval: 1 * time.Second,
			MaxAttempts:  10,
			BaseBackoff:  2 * time.Second,
			MaxBackoff:   5 * time.Minute,
		},
		Approver: ApproverConfig{
			BaseURL:      "http://127.0.0.1:18090",
			TenantID:     "default",
			ServiceUser:  "devmaster-service",
			ApproverUser: "release-approver",
			ProcessKey:   "devmaster-release-approval",
			PollInterval: 5 * time.Second,
			PollTimeout:  30 * time.Minute,
		},
		Notify: NotifyConfig{
			Enabled:               false,
			NATSURL:               "nats://127.0.0.1:4222",
			Tenant:                "devmaster",
			RecipientID:           "team:devmaster",
			ApprovalReminderAfter: time.Hour,
		},
		Gitea: GiteaConfig{
			BaseURL:        "http://127.0.0.1:3123",
			Owner:          "meshadmin",
			Repo:           "hosp",
			OrganizationID: "00000000-0000-0000-0000-000000000001",
		},
		Artifact: ArtifactConfig{
			Enabled:          false,
			Address:          "127.0.0.1:50071",
			Issuer:           "http://127.0.0.1:8180/realms/artifact",
			ClientID:         "content-worker",
			TenantID:         "00000000-0000-0000-0000-000000000001",
			OrganizationID:   "00000000-0000-0000-0000-000000000001",
			Namespace:        "devmaster",
			TestReportType:   "devmaster.test-report",
			ReleaseNotesType: "devmaster.release-notes",
			Timeout:          30 * time.Second,
		},
		Subjects: SubjectRegistryConfig{
			Enabled: false,
			Address: "127.0.0.1:50095",
			Timeout: 5 * time.Second,
		},
	}
}

// Load 读取 YAML（可选）并叠加环境变量，最后做一次校验。
func Load(path string) (Config, error) {
	cfg := Default()
	if path != "" {
		raw, err := os.ReadFile(path)
		if err != nil {
			return Config{}, fmt.Errorf("read config %s: %w", path, err)
		}
		if err := yaml.Unmarshal(raw, &cfg); err != nil {
			return Config{}, fmt.Errorf("parse config %s: %w", path, err)
		}
	}
	if err := applyEnv(&cfg); err != nil {
		return Config{}, err
	}
	if err := cfg.Validate(); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

func applyEnv(cfg *Config) error {
	setString(&cfg.Environment, "DEVMASTER_ENV")
	setString(&cfg.Server.GRPCAddress, "DEVMASTER_GRPC_ADDRESS")
	setString(&cfg.Server.HTTPAddress, "DEVMASTER_HTTP_ADDRESS")
	setString(&cfg.Database.Host, "DEVMASTER_DATABASE_HOST")
	setInt(&cfg.Database.Port, "DEVMASTER_DATABASE_PORT")
	setString(&cfg.Database.Name, "DEVMASTER_DATABASE_NAME")
	setString(&cfg.Database.User, "DEVMASTER_DATABASE_USER")
	setString(&cfg.Database.Password, "DEVMASTER_DATABASE_PASSWORD")
	setString(&cfg.Database.RuntimeURL, "DEVMASTER_RUNTIME_DATABASE_URL")
	setString(&cfg.Database.ControlURL, "DEVMASTER_CONTROL_DATABASE_URL")
	setString(&cfg.Database.RelayURL, "DEVMASTER_RELAY_DATABASE_URL")
	setString(&cfg.NATS.URL, "DEVMASTER_NATS_URL")
	setString(&cfg.NATS.Stream, "DEVMASTER_NATS_STREAM")
	setString(&cfg.Suite.CompanyRef, "DEVMASTER_SUITE_COMPANY_REF")
	setString(&cfg.Suite.NATS.URL, "DEVMASTER_SUITE_NATS_URL")
	setString(&cfg.Suite.NATS.Stream, "DEVMASTER_SUITE_NATS_STREAM")
	setString(&cfg.Temporal.HostPort, "DEVMASTER_TEMPORAL_HOSTPORT")
	setString(&cfg.Temporal.Namespace, "DEVMASTER_TEMPORAL_NAMESPACE")
	setString(&cfg.Approver.BaseURL, "DEVMASTER_APPROVER_BASE_URL")
	setString(&cfg.Approver.ProcessKey, "DEVMASTER_APPROVER_PROCESS_KEY")
	setString(&cfg.Gitea.BaseURL, "DEVMASTER_GITEA_BASE_URL")
	setString(&cfg.Gitea.Token, "DEVMASTER_GITEA_TOKEN")
	setString(&cfg.Gitea.Owner, "DEVMASTER_GITEA_OWNER")
	setString(&cfg.Gitea.Repo, "DEVMASTER_GITEA_REPO")
	setString(&cfg.Gitea.WebhookSecret, "DEVMASTER_GITEA_WEBHOOK_SECRET")
	setString(&cfg.Gitea.OrganizationID, "DEVMASTER_GITEA_ORGANIZATION_ID")
	setBool(&cfg.Notify.Enabled, "DEVMASTER_NOTIFY_ENABLED")
	setString(&cfg.Notify.NATSURL, "DEVMASTER_NOTIFY_NATS_URL")
	setString(&cfg.Notify.Tenant, "DEVMASTER_NOTIFY_TENANT")
	setString(&cfg.Notify.RecipientID, "DEVMASTER_NOTIFY_RECIPIENT_ID")
	setDuration(&cfg.Notify.ApprovalReminderAfter, "DEVMASTER_NOTIFY_APPROVAL_REMINDER_AFTER")
	setBool(&cfg.Auth.Enabled, "DEVMASTER_AUTH_ENABLED")
	setString(&cfg.Auth.Issuer, "DEVMASTER_AUTH_ISSUER")
	setString(&cfg.Auth.Audience, "DEVMASTER_AUTH_AUDIENCE")
	if raw := strings.TrimSpace(os.Getenv("DEVMASTER_AUTH_CLIENT_ALLOWLISTS")); raw != "" {
		var allowlists map[string][]string
		if err := json.Unmarshal([]byte(raw), &allowlists); err != nil {
			return fmt.Errorf("DEVMASTER_AUTH_CLIENT_ALLOWLISTS must be a JSON object of client id to methods: %w", err)
		}
		cfg.Auth.ClientAllowlists = allowlists
	}
	setBool(&cfg.Artifact.Enabled, "DEVMASTER_ARTIFACT_ENABLED")
	setString(&cfg.Artifact.Address, "DEVMASTER_ARTIFACT_ADDRESS")
	setString(&cfg.Artifact.Issuer, "DEVMASTER_ARTIFACT_ISSUER")
	setString(&cfg.Artifact.TokenURL, "DEVMASTER_ARTIFACT_TOKEN_URL")
	setString(&cfg.Artifact.ClientID, "DEVMASTER_ARTIFACT_CLIENT_ID")
	setString(&cfg.Artifact.ClientSecret, "DEVMASTER_ARTIFACT_CLIENT_SECRET")
	setString(&cfg.Artifact.TenantID, "DEVMASTER_ARTIFACT_TENANT_ID")
	setString(&cfg.Artifact.OrganizationID, "DEVMASTER_ARTIFACT_ORGANIZATION_ID")
	setString(&cfg.Artifact.Namespace, "DEVMASTER_ARTIFACT_NAMESPACE")
	setString(&cfg.Platform.Addr, "DEVMASTER_PLATFORM_ADDR")
	setString(&cfg.Platform.Token, "DEVMASTER_PLATFORM_TOKEN")
	setString(&cfg.Platform.TLSCertFile, "DEVMASTER_PLATFORM_TLS_CERT_FILE")
	setString(&cfg.Platform.TLSKeyFile, "DEVMASTER_PLATFORM_TLS_KEY_FILE")
	setString(&cfg.Platform.ExportDir, "DEVMASTER_PLATFORM_EXPORT_DIR")
	setBool(&cfg.Subjects.Enabled, "DEVMASTER_SUBJECT_REGISTRY_ENABLED")
	setString(&cfg.Subjects.Address, "DEVMASTER_SUBJECT_REGISTRY_ADDRESS")
	setString(&cfg.Subjects.ServiceToken, "DEVMASTER_SUBJECT_REGISTRY_TOKEN")
	setBool(&cfg.Chamber.Enabled, "DEVMASTER_CHAMBER_ENABLED")
	setString(&cfg.Chamber.Address, "DEVMASTER_CHAMBER_ADDRESS")
	setString(&cfg.Chamber.TokenURL, "DEVMASTER_CHAMBER_TOKEN_URL")
	setString(&cfg.Chamber.ClientID, "DEVMASTER_CHAMBER_CLIENT_ID")
	setString(&cfg.Chamber.ClientSecret, "DEVMASTER_CHAMBER_CLIENT_SECRET")
	setString(&cfg.Chamber.TenantID, "DEVMASTER_CHAMBER_TENANT_ID")
	setDuration(&cfg.Chamber.Timeout, "DEVMASTER_CHAMBER_TIMEOUT")
	setBool(&cfg.Chamber.TLS, "DEVMASTER_CHAMBER_TLS")
	return nil
}

// Validate 是"生产拒启"的唯一入口。
func (c Config) Validate() error {
	switch c.Environment {
	case EnvDevelopment, EnvTest, EnvProduction:
	default:
		return fmt.Errorf("unknown environment %q", c.Environment)
	}
	if c.Database.Name == "" || c.Database.User == "" {
		return errors.New("database.name and database.user are required")
	}
	if c.Outbox.BatchSize <= 0 || c.Outbox.MaxAttempts <= 0 {
		return errors.New("outbox.batch_size and outbox.max_attempts must be positive")
	}
	if c.Environment == EnvProduction {
		if !c.Auth.Enabled {
			return errors.New("auth.enabled must be true in production")
		}
		issuers := c.Auth.EffectiveIssuers()
		if len(issuers) == 0 {
			return errors.New("auth.issuers (or auth.issuer/audience) are required in production")
		}
		for idx, issuer := range issuers {
			if strings.TrimSpace(issuer.Issuer) == "" || strings.TrimSpace(issuer.Audience) == "" {
				return fmt.Errorf("auth.issuers[%d]: issuer and audience are required", idx)
			}
		}
		if strings.TrimSpace(c.Database.RuntimeURL) == "" ||
			strings.TrimSpace(c.Database.ControlURL) == "" ||
			strings.TrimSpace(c.Database.RelayURL) == "" {
			return errors.New("database.runtime_url/control_url/relay_url are required in production")
		}
		hasOrganizations := false
		for _, issuer := range issuers {
			if issuer.Organizations {
				hasOrganizations = true
				break
			}
		}
		if !hasOrganizations {
			return errors.New("production requires at least one auth issuer with organizations=true (orchard)")
		}
		if strings.TrimSpace(c.Platform.Addr) == "" || strings.TrimSpace(c.Platform.Token) == "" {
			return errors.New("platform.addr and platform.token are required in production")
		}
		if len(strings.TrimSpace(c.Integrations.BFFSharedSecret)) < 32 {
			return errors.New("integrations.bff_shared_secret must be at least 32 chars in production")
		}
		// 发布证据是审计事实：生产环境关掉存证等于发布链缺一环。
		if !c.Artifact.Enabled {
			return errors.New("artifact.enabled must be true in production")
		}
	}
	if strings.TrimSpace(c.Platform.Addr) != "" && strings.TrimSpace(c.Platform.Token) == "" {
		return errors.New("platform.token is required when platform.addr is set")
	}
	if strings.TrimSpace(c.Platform.Addr) != "" && (strings.TrimSpace(c.Platform.TLSCertFile) == "") !=
		(strings.TrimSpace(c.Platform.TLSKeyFile) == "") {
		return errors.New("platform.tls_cert_file and platform.tls_key_file must be set together")
	}
	if c.Artifact.Enabled {
		if strings.TrimSpace(c.Artifact.Address) == "" ||
			strings.TrimSpace(c.Artifact.ClientID) == "" ||
			strings.TrimSpace(c.Artifact.ClientSecret) == "" {
			return errors.New("artifact.address and client credentials are required when artifact is enabled")
		}
		if strings.TrimSpace(c.Artifact.TokenURL) == "" && strings.TrimSpace(c.Artifact.Issuer) == "" {
			return errors.New("artifact.token_url or artifact.issuer is required when artifact is enabled")
		}
	}
	return nil
}

func (c Config) DSN() string { return c.Database.DSN() }

func (c DatabaseConfig) DSN() string {
	return fmt.Sprintf("postgres://%s:%s@%s:%d/%s?sslmode=%s",
		c.User, c.Password, c.Host, c.Port, c.Name, c.SSLMode)
}

func setString(target *string, key string) {
	if value := strings.TrimSpace(os.Getenv(key)); value != "" {
		*target = value
	}
}

func setInt(target *int, key string) {
	if value := strings.TrimSpace(os.Getenv(key)); value != "" {
		if parsed, err := strconv.Atoi(value); err == nil {
			*target = parsed
		}
	}
}

func setDuration(target *time.Duration, key string) {
	if value := strings.TrimSpace(os.Getenv(key)); value != "" {
		if parsed, err := time.ParseDuration(value); err == nil {
			*target = parsed
		}
	}
}

func setBool(target *bool, key string) {
	if value := strings.TrimSpace(os.Getenv(key)); value != "" {
		if parsed, err := strconv.ParseBool(value); err == nil {
			*target = parsed
		}
	}
}
