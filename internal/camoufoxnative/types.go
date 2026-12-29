package camoufoxnative

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// ErrAuthenticationRequired 表示隔离账户需要恢复登录
var ErrAuthenticationRequired = errors.New("隔离登录态失效")

// ErrRegionNotSupported 表示 AI Studio 不支持当前出口地区
var ErrRegionNotSupported = errors.New("AI Studio 不支持当前出口地区，为该账户或全局代理换用支持地区的出口")

// ErrAgeRequirement 表示账户未满足 AI Studio 的年龄要求
var ErrAgeRequirement = errors.New("账户未满足 AI Studio 的年龄要求（年满 18 岁），在 Google 账户中核对生日或完成年龄验证")

// ErrWorkspaceDisabled 表示账户所属的 Google Workspace 没有开放 AI Studio
var ErrWorkspaceDisabled = errors.New("账户所属的 Google Workspace 没有开放 AI Studio，联系组织管理员开启")

// ErrServiceRestricted 表示 Google 限制该账户使用 AI Studio
var ErrServiceRestricted = errors.New("Google 已限制该账户使用 AI Studio")

// ErrAccountVerification 表示 Google 要求先验证账户才能继续使用 Gemini API
var ErrAccountVerification = errors.New("Google 要求先验证该账户才能继续使用 Gemini API，在官网完成账户验证")

// ErrProxyUnreachable 表示配置的代理无法连接
var ErrProxyUnreachable = errors.New("代理无法连接")

const (
	// AvailableRegionsURL 是官网在出口地区不受支持时跳转的页面
	AvailableRegionsURL = "https://aistudio.google.com/docs/available-regions"
	// AgeRequirementsURL 是官网在账户未满足年龄要求时跳转的页面
	AgeRequirementsURL = "https://aistudio.google.com/docs/troubleshoot-ai-studio#age-requirements"
	// WorkspaceURL 是官网在 Workspace 没有开放 AI Studio 时跳转的页面
	WorkspaceURL = "https://aistudio.google.com/docs/workspace"
	// AccountVerificationURL 是上游要求验证账户时给出的验证页面
	AccountVerificationURL = "https://aistudio.google.com/verify-account"
)

// AccessDenial 是官网拒绝出口或账户使用 AI Studio 的原因与跳转页
type AccessDenial struct {
	Err error
	URL string
}

func (denial *AccessDenial) Error() string {
	return fmt.Sprintf("%v，官网跳转 %s", denial.Err, denial.URL)
}

func (denial *AccessDenial) Unwrap() error {
	return denial.Err
}

// DenialForMessage 返回官网对 GetLoggingContext 403 消息跳转的原因与页面，以及生成请求 403 消息要求验证账户时的验证页面，其他消息返回 nil
func DenialForMessage(message string) *AccessDenial {
	if strings.HasPrefix(message, "Your account must be verified before it can continue using the Gemini API.") {
		return &AccessDenial{Err: ErrAccountVerification, URL: AccountVerificationURL}
	}
	switch message {
	case "Early Access Apps disabled.", "Core data access for Early Access Apps disabled.", "AI Studio app is disabled.":
		return &AccessDenial{Err: ErrWorkspaceDisabled, URL: WorkspaceURL}
	case "Region not supported.":
		return &AccessDenial{Err: ErrRegionNotSupported, URL: AvailableRegionsURL}
	case "Account not supported.":
		return &AccessDenial{Err: ErrAgeRequirement, URL: AgeRequirementsURL}
	}
	return nil
}

// PageDenial 返回 AI Studio 页面载入跳转到的地址对应的拒绝原因，其他地址返回 nil
func PageDenial(location *url.URL) *AccessDenial {
	var reason error
	switch {
	case location.Hostname() == "accounts.google.com" && location.Path == "/info/servicerestricted":
		reason = ErrServiceRestricted
	case location.Hostname() != "aistudio.google.com":
		return nil
	case strings.HasSuffix(location.Path, "/available-regions"):
		return &AccessDenial{Err: ErrRegionNotSupported, URL: location.String()}
	case strings.HasSuffix(location.Path, "/troubleshoot-ai-studio"):
		return &AccessDenial{Err: ErrAgeRequirement, URL: location.String()}
	case strings.HasSuffix(location.Path, "/docs/workspace"):
		return &AccessDenial{Err: ErrWorkspaceDisabled, URL: location.String()}
	default:
		return nil
	}
	return &AccessDenial{Err: reason, URL: location.String()}
}

// StartupStage 表示 WAA runtime 的启动阶段
type StartupStage string

// CloseTimeout 是正常关闭一个浏览器 Worker 的最长时间上限
const CloseTimeout = 36 * time.Second

const (
	StartupPreparingBrowser StartupStage = "preparing_browser"
	StartupLaunchingBrowser StartupStage = "launching_browser"
	StartupConnectingBiDi   StartupStage = "connecting_bidi"
	StartupLoadingAIStudio  StartupStage = "loading_ai_studio"
	StartupLocatingWAA      StartupStage = "locating_waa"
	StartupBootstrappingWAA StartupStage = "bootstrapping_waa"
)

// Options 定义单个 AI Studio 账户的 WAA runtime 配置
type Options struct {
	ExecutablePath   string
	StorageStatePath string
	Model            string
	Locale           string
	Timezone         string
	Proxy            string
	ProxyBypass      string
	Headless         bool
	SharedBrowser    bool
	liveView         bool
	AuthUser         int
	CacheDirectory   string
	ReadyTimeout     time.Duration
	Log              io.Writer
	StartupProgress  func(StartupStage)
	// PageReady 在 SpiderMonkey 后端页面就绪（公共协议头与目录可用、WAA 尚未就绪）时调用一次，调用前账户页面已登记到页面注册表
	PageReady func()
	// RefreshCookies 在重建 WAA VM 前刷新即将到期的 DBSC 绑定 Cookie，为空时跳过
	RefreshCookies func(context.Context) error
	// CookiesChanged 在浏览器中的登录 Cookie 变化后调用，参数与 StorageCookies 的返回值相同；同一 Worker 的调用依次进行
	CookiesChanged func([]byte)
}

type prewarmNavigateGateKey struct{}

// WithPrewarmNavigateGate 在 ctx 中附带预热阶段同出口页面导航的串行闸门，只作用于预热载入，不进入请求路径
func WithPrewarmNavigateGate(ctx context.Context, acquire func(context.Context) (func(), error)) context.Context {
	if acquire == nil {
		return ctx
	}
	return context.WithValue(ctx, prewarmNavigateGateKey{}, acquire)
}

// AcquirePrewarmNavigate 若 ctx 附带预热导航闸门则取得名额并返回释放函数，否则返回 nil
func AcquirePrewarmNavigate(ctx context.Context) (func(), error) {
	acquire, _ := ctx.Value(prewarmNavigateGateKey{}).(func(context.Context) (func(), error))
	if acquire == nil {
		return nil, nil
	}
	return acquire(ctx)
}

// FrontendBundle 表示地址是官网前端主程序，即页面以 base-js 载入的 boq-makersuite 脚本 m=_b 模块
func FrontendBundle(address *url.URL) bool {
	return strings.EqualFold(address.Hostname(), "www.gstatic.com") && strings.Contains(address.Path, "/boq-makersuite/_/js/") && strings.HasSuffix(address.Path, "/m=_b")
}

// PageCatalog 是会话页面载入时 GetLoggingContext、GetAiStudioBenefitTier 与 ListModels 的响应正文与页面启动元数据
type PageCatalog struct {
	Logging []byte
	Tier    []byte
	Models  []byte
	// Bundle 是页面载入的官网前端主程序地址
	Bundle string
	// BuildAgency 是页面启动数据 TSDtV 中标志 45831005 的取值，未出现或非布尔时为 nil
	BuildAgency *bool
	// InteractionModels 是页面启动数据 TSDtV 中标志 45898955 列出的模型名（models/<ID>）
	// InteractionBackground 是标志 45898956 的取值
	InteractionModels     []string
	InteractionBackground bool
	// DefaultModel 是页面启动数据 TSDtV 中标志 45863024 的默认对话模型名（models/<ID>），缺失时为空
	DefaultModel string
}

// State 返回 WAA runtime 的当前页面与 bootstrap 结果
type State struct {
	PID         int
	PageURL     string
	// PageModel 是页面载入后实际选中的对话模型 ID（不含 models/ 前缀）
	PageModel   string
	UserAgent   string
	SnapshotKey string
	Headers     http.Header
}

// Download 保留供管理状态 JSON 结构体序列化兼容（插件内始终使用进程内 SpiderMonkey，不下载外部浏览器）
type Download struct {
	Stage      string `json:"stage"`
	Downloaded int64  `json:"downloaded"`
	Total      int64  `json:"total"`
}

// LiveView 保留供管理接口签名兼容（插件模式仅支持粘贴 Cookie / StorageState 导入）
type LiveView struct{}

func NewLiveView() *LiveView {
	return &LiveView{}
}

func (v *LiveView) Close() {}

// windowsChromeHeight 为 Windows 版 Camoufox 顶部浏览器界面的 CSS 像素高度
const windowsChromeHeight = 85

// pointerMoveDuration 是可信指针从别处移到目标元素所用的基准毫秒数
const pointerMoveDuration = 120

func number(value any) (float64, bool) {
	switch item := value.(type) {
	case float64:
		return item, true
	case int:
		return float64(item), true
	default:
		return 0, false
	}
}
