// SPDX-FileCopyrightText: 2026 yreidev 与贡献者（见 NOTICE）
// SPDX-License-Identifier: AGPL-3.0-only
// 复制或改写本文件须保留以上声明，并按 NOTICE 的署名条款注明出处：https://github.com/linguo2625469/workbuddy2api-panel

// headers.go 构造上游请求头：对话（ChatHeaders）、桌面端后台服务经请求框架发的请求（BillingHeaders）、
// 后台服务 AuthService 自己发的积分与签到（authServiceHeaders）、刷新令牌（RefreshHeaders），以及请求
// 框架的公共形状（frameworkHeaders）。
package upstream

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/linguo2625469/workbuddy2api-panel/internal/auth"
	"github.com/linguo2625469/workbuddy2api-panel/internal/session"
)

// 官方取值依据：WorkBuddy 桌面端安装包（国内版 WorkBuddy 5.13.2、内置 CLI @tencent-ai/codebuddy-code
// 2.185.0；国际版 WorkBuddy AI 5.13.4、内置 CLI 2.185.0）。对话、刷新令牌、模型目录由内置
// CLI 发；积分、签到、成长任务、旅行、上报由桌面端后台服务发。两者用同一套请求框架，UA 段序不同。
const (
	// defaultClientVersionCN / defaultClientVersionGlobal 两域桌面端版本（UA、X-IDE-Version 与 X-Client-Version）。
	// config upstream.client_version 可覆盖（两域共用一个值，空 = 内置默认）。
	// 国内版 5.13.2 与内置 CLI 2.185.0 是 2026-12-18 本机安装包（Windows 5.13.2）核对，头形状与 5.13.1
	// （12-14 上游按 macOS arm64 5.13.1.46203104 静态解包）一致；
	// 国际版 5.13.4 是 2026-12-26 上游解包核对（内置 CLI 2.185.0）。
	defaultClientVersionCN     = "5.13.2"
	defaultClientVersionGlobal = "5.13.4"
	// defaultCliVersionCN / defaultCliVersionGlobal 两域桌面端内置 CLI 的版本（UA 的 `CLI/<ver>` 段与
	// extra_vars.harnessMetadata.harnessVersion）。config upstream.cli_version 可覆盖（两域共用一个值，空 = 内置默认）。
	defaultCliVersionCN     = "2.185.0"
	defaultCliVersionGlobal = "2.185.0"
	// deploymentType 两域 product.json 的 deploymentType。官方请求框架的 ProductEndpointHttpInterceptor
	// 把它作为 X-Product 加到经过框架的每个请求上（对话、刷新令牌、模型目录、积分等都在内）。
	deploymentType = "SaaS"
	// X-Stainless-* 的固定取值依据：内置 CLI 的对话经 OpenAI SDK（@openai 的 JS 版）发出，SDK 的
	// buildHeaders 给每个请求加这组头（2026-12-14 实包核对国内版 5.13.1 / CLI 2.185.0 与国际版
	// 5.12.4 / CLI 2.181.0 的 lazy-lite-wb 分块，两域均已升至 7.39.0；5.12.5 的 SDK 分块未单独重抽），axiosToFetchAdapter 把 SDK 的头
	// 原样交给出站（只删 authorization 与 user-agent）。
	//   - stainlessPackageVersionCN / stainlessPackageVersionGlobal：SDK 版本（X-Stainless-Package-Version）。
	//     两域均为 7.39.0（上游 12-14 静态解包核对；此前国际版 5.12.3 沿用 6.25.0）。
	//   - stainlessTimeout：X-Stainless-Timeout，SDK 取客户端 timeout（桌面端 resolveRequestTimeoutMs
	//     默认 1200000ms，未设 CODEBUDDY_FIRST_TOKEN_TIMEOUT_MS）/1000 = 1200。
	//   - stainlessRetryCount：X-Stainless-Retry-Count 是当前重试计数；桌面端 maxRetries=0，只发一次，恒 0。
	stainlessPackageVersionCN     = "7.39.0"
	stainlessPackageVersionGlobal = "7.39.0"
	stainlessTimeout              = "1200"
	stainlessRetryCount           = "0"
	// nodeRuntimeVersionCN / nodeRuntimeVersionGlobal 两域桌面端 Electron 内置的 Node 版本
	// （X-Stainless-Runtime-Version = process.version）。2026-12-14 实包核对国内版 5.13.1、国际版
	// 5.12.4 均为 Electron 37.10.3（国内版实测 Node v22.21.1）；5.12.5 的 Electron 未单独重抽。
	nodeRuntimeVersionCN     = "v22.21.1"
	nodeRuntimeVersionGlobal = "v22.21.1"
)

// clientVersion 生效的桌面端版本：Client.ClientVersion 非空则取之，否则按账号域取内置默认。
func (c *Client) clientVersion(a *auth.Auth) string {
	if c != nil && c.ClientVersion != "" {
		return c.ClientVersion
	}
	if a != nil && a.IsGlobal() {
		return defaultClientVersionGlobal
	}
	return defaultClientVersionCN
}

// cliVersion 生效的 CLI 版本：Client.CliVersion 非空则取之，否则按账号域取内置默认。
func (c *Client) cliVersion(a *auth.Auth) string {
	if c != nil && c.CliVersion != "" {
		return c.CliVersion
	}
	if a != nil && a.IsGlobal() {
		return defaultCliVersionGlobal
	}
	return defaultCliVersionCN
}

// applicationNameFor 两域桌面端 product.json 的 applicationName：国内版 "WorkBuddy"，国际版
// "workbuddy-ai"（productName 是 "WorkBuddy AI"，UA 里用的是 applicationName）。
func applicationNameFor(a *auth.Auth) string {
	if a != nil && a.IsGlobal() {
		return "workbuddy-ai"
	}
	return "WorkBuddy"
}

// defaultCLIUA 内置 CLI 的 UA（UserAgentHttpInterceptor）：
// `<platform>/<ver> <applicationName>/<ver> CLI/<cli>`，platform 由桌面端固定传 "WorkBuddy"。
// 国内版 `WorkBuddy/5.13.2 WorkBuddy/5.13.2 CLI/2.185.0`，国际版 `WorkBuddy/5.12.5 workbuddy-ai/5.12.5 CLI/2.181.0`。
func (c *Client) defaultCLIUA(a *auth.Auth) string {
	v := c.clientVersion(a)
	return "WorkBuddy/" + v + " " + applicationNameFor(a) + "/" + v + " CLI/" + c.cliVersion(a)
}

// defaultDaemonUA 桌面端后台服务的 UA（WorkbuddyUserAgentHttpInterceptor）：
// `<applicationName>/<ver> <platform>/<ver> CLI/<cli>`。后台服务的 platform 取产品配置的
// applicationName（WorkbuddyClientInfoProvider.initClientInfo）：桌面端只给内置 CLI 的进程设
// CLIENT_INFO_PLATFORM=WorkBuddy，后台服务的子进程环境里没有（buildDaemonProcessEnv），所以两段都是
// 应用名。国内版 `WorkBuddy/5.13.2 WorkBuddy/5.13.2 CLI/2.185.0`，和 CLI 的 UA 一样；国际版
// `workbuddy-ai/5.12.5 workbuddy-ai/5.12.5 CLI/2.181.0`。2026-10-31 读 5.8.3、5.9.4 安装包核对，
// 11-26 随国际版 5.11.7 复读、12-06 随国内版 5.12.3 复读（UA 段序未变），12-14 随国内版 5.13.1 / 国际版 5.12.4 复核、12-16 随国际版 5.12.5 复核（段序未变），同类项目 misakano7545/workbuddy2api-panel 的真机抓包也是这样；1.8.0 及以前国际版第二段发的是 WorkBuddy。
func (c *Client) defaultDaemonUA(a *auth.Auth) string {
	app, v := applicationNameFor(a), c.clientVersion(a)
	return app + "/" + v + " " + app + "/" + v + " CLI/" + c.cliVersion(a)
}

// userAgent 内置 CLI 发的请求（对话、模型目录）的 UA。
// config user_agent 显式覆盖优先（几类请求共用这一个值）。
func (c *Client) userAgent(a *auth.Auth) string {
	if c != nil && c.UserAgent != "" {
		return c.UserAgent
	}
	return c.defaultCLIUA(a)
}

// daemonUserAgent 桌面端后台服务经请求框架发的请求（登录、刷新令牌、上报）的 UA。
// config user_agent 显式覆盖优先；显式 client_name="SaaS"（旧行为）时不设 UA。
func (c *Client) daemonUserAgent(a *auth.Auth) string {
	if c != nil && c.UserAgent != "" {
		return c.UserAgent
	}
	if c.attributionClientName() == "SaaS" {
		return ""
	}
	return c.defaultDaemonUA(a)
}

// refreshUserAgent 刷新令牌和刷新后取账号的 UA。桌面端的令牌由后台服务刷新（common2.js 里两个登录
// 提供者的 refreshSession，走后台服务的请求框架），所以取后台服务的 UA；国内版和对话的 UA 一样，国际版
// 两段都是 workbuddy-ai（1.8.0 及以前用的是对话的 UA）。client_name="SaaS"（旧行为）时后台服务的请求
// 不带 UA，刷新仍照以前带对话的 UA。
func (c *Client) refreshUserAgent(a *auth.Auth) string {
	if ua := c.daemonUserAgent(a); ua != "" {
		return ua
	}
	return c.userAgent(a)
}

// resolveDeviceToken 解析本次请求的 X-Device-Token 取值。
// 优先级（实时源优先，避免账号文件里落盘的陈旧静态值挡住新鲜外部令牌）：
//  1. 按号 HTTP 推送（PUT /panel/api/accounts/{uid}/device_token）
//  2. Client.DeviceTokenFile（外部实时单文件或按号目录 <dir>/<uid>.txt，5 秒热读；目录模式缺号绝不跨号回退）
//  3. 全局 HTTP 推送（PUT /panel/api/device_token）
//  4. auth.Auth.DeviceToken（账号级静态覆盖）
//  5. Client.DeviceToken（config 全局静态兜底；当已启用按号推送且未设全局推送时不跨号兜底）
//
// 全部为空或未配置时返回空串（调用方不注入该头，绝不伪造）。
func (c *Client) resolveDeviceToken(a *auth.Auth) string {
	uid := ""
	if a != nil {
		uid = a.UID
	}
	perPush, globalPush, hasPerPush := c.resolvePushedDeviceToken(uid)
	if perPush != "" {
		return perPush
	}
	if dtFile := c.deviceTokenFileValue(); dtFile != "" {
		if isDeviceTokenDir(dtFile) {
			tok, _ := readDeviceTokenSource(dtFile, uid)
			return tok
		}
		if tok, _ := readDeviceTokenSource(dtFile, uid); tok != "" {
			return tok
		}
	}
	if globalPush != "" {
		return globalPush
	}
	if a != nil && a.DeviceToken != "" {
		return a.DeviceToken
	}
	if c != nil && c.DeviceToken != "" && (!hasPerPush || uid == "") {
		return c.DeviceToken
	}
	return ""
}

// injectDeviceToken 在 req 注入 X-Device-Token 头（仅当取到非空 token）。用在签到
// （官方 buildHeadersWithTuringToken）、登录前的 auth/state，以及对话上。官方的对话也带：桌面端后台
// 服务每次提问前现取图灵盾设备令牌加在模型请求上（取不到时改发 X-Device-Token-Error，两样都没有
// 时都不发）。网关在 Linux 做不出真令牌，对话只在使用者填了 device_token 时照发，没填就不发——对应
// 官方「两样都没有」的状态，不造 X-Device-Token-Error，见 docs/official-client.md「几类请求」。
func (c *Client) injectDeviceToken(req *http.Request, a *auth.Auth) {
	if tok := c.resolveDeviceToken(a); tok != "" {
		req.Header.Set("X-Device-Token", tok)
	}
}

// frameworkHeaders 官方请求框架（restOperations）给非对话请求加的头：axios 的 Accept、框架默认的
// X-Requested-With，以及各拦截器补的头——CommonHeaderHttpInterceptor 的 X-Request-ID（UUID v4
// 去连字符，32 位十六进制，每个请求新生成）、ProductEndpointHttpInterceptor 的 X-Product、UA、
// AuthenticationHttpInterceptor 的账号头（Authorization、X-User-Id、企业号的 X-Enterprise-Id 与同值的
// X-Tenant-Id、X-Domain，账号有部门全名时的 X-Department-Info）。
// Content-Type 只在 GET 以外的请求上设（官方 GET 不带，POST 都带 JSON 体；网关几个不带体的 POST
// 不是桌面端的接口，保持以前也带的样子）。官方不发的 Origin / Referer / Accept-Language /
// X-CodeBuddy-Request / X-Machine-ID / X-Session-ID 一概不发；需要的个别请求（积分的
// Accept-Language、签到的 X-Device-Token、刷新的 X-Refresh-Token）由调用方另加。ua 为空不设 UA。
func (c *Client) frameworkHeaders(req *http.Request, a *auth.Auth, ua string) {
	req.Header.Set("Accept", "application/json, text/plain, */*")
	req.Header.Set("Accept-Encoding", acceptEncodingAxios)
	if req.Method != http.MethodGet && req.Method != http.MethodHead {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("X-Requested-With", "XMLHttpRequest")
	if req.Header.Get("X-Request-ID") == "" {
		req.Header.Set("X-Request-ID", session.NewUUIDv4Hex())
	}
	req.Header.Set("X-Product", deploymentType)
	if ua != "" {
		req.Header.Set("User-Agent", ua)
	}
	if at := a.AccessTokenValue(); at != "" {
		req.Header.Set("Authorization", "Bearer "+at)
	}
	if a.UID != "" {
		req.Header.Set("X-User-Id", a.UID)
	}
	if a.IsEnterprise() {
		req.Header.Set("X-Enterprise-Id", a.EnterpriseID)
		req.Header.Set("X-Tenant-Id", a.EnterpriseID)
	}
	injectDepartment(req, a)
	if d := chatDomain(a); d != "" {
		req.Header.Set("X-Domain", d)
	}
	c.injectClientIdentity(req, a)
}

// injectDepartment 账号有部门全名（企业号）时带 X-Department-Info，值原样（官方
// AuthenticationHttpInterceptor：account.departmentFullName 非空才加）。官方用 Node 发请求，
// 头的值里有超出 Latin-1 的字符时 Node 会直接报错；上游返回的部门全名是什么样子没有企业号
// 实测过（未确认），网关照原样发 UTF-8。
func injectDepartment(req *http.Request, a *auth.Auth) {
	if d := a.DepartmentValue(); d != "" {
		req.Header.Set("X-Department-Info", d)
	}
}

// billingAcceptLanguage 积分包查询的 Accept-Language：官方按界面语言只发 "zh" 或 "en"
// （AuthService 的 resolveAcceptLanguage），国内版取 zh、国际版取 en。
func billingAcceptLanguage(a *auth.Auth) string {
	if a != nil && a.IsGlobal() {
		return "en"
	}
	return "zh"
}

// ChatMeta 一次 chat 出站的会话头族元数据（issue #35：后台按 X-Conversation-Request-ID
// 聚合请求，官方客户端一次 user send 内所有 tool call/重试/换号复用同一个 ID）。
// handler 在轮转循环外生成 conversationID / conversationRequestID，循环内每次出站
// 复用同值；TraceID 透传入站值（空 = 回落 conversationRequestID）。
// messageID（消息级）由 ChatHeaders 内部生成；handler 需要与 harnessMetadata 同源时经
// MessageID 预先指定，同轮的重试与换号因此复用同一个消息 id。
type ChatMeta struct {
	ConversationID        string // X-Conversation-ID：入站对话由 handler 定好（session.OutboundConversationID）；空则新生成
	ConversationRequestID string // X-Conversation-Request-ID：聚合主键，必发
	MessageID             string // X-Conversation-Message-ID / X-Request-ID：空则 ChatHeaders 内部新生成；指定时与 harnessMetadata 同源
	ClientSendTime        int64  // baggage 里的 workbuddy.client_send_time（Unix 毫秒）；<=0 时由 ChatHeaders 取当前时刻
	// HarnessStep 当前对话轮内的步骤位置（extra_vars.harnessMetadata 的 stepIndex 与上一步消息 id）；
	// nil 按首步（stepIndex=0，无 previous）处理。见 session.HarnessTracker。
	HarnessStep *session.HarnessStep
	// PromptCacheKey 客户端显式携带 prompt_cache_key 时的按账号隔离值；空表示不改写原字段。
	PromptCacheKey string
	TraceID        string // X-Trace-ID：入站透传值，空则回落 conversationRequestID
	ExpertID       string // X-Expert-Id：专家对话的专家 id；空 = 普通对话，不发
	ExpertTeamTask bool   // X-Expert-Team-Task：专家团（市场 expert_type=team）为 true，只和 ExpertID 一起发
	Protected      bool   // X-Moderation-Type: ["protected"]：云端 / 付费专家的对话才发（见 MarketExpert.Protected）
	// Model 本次请求的模型名。只有 VSCode 身份用到（X-Model-ID 与两个 monitor 时间戳），
	// 其余身份不发这些头。
	Model string
	// Identity 这次出站用哪套身份（auth.Product* 之一）。空 = 按账号凭证里的 product 走；
	// 非空是服务端按 429 自动换身份时显式指定（见 server/identity.go）。
	Identity string
}

// ChatHeaders 设置 chat 出站请求头。形状对齐桌面端内置 CLI 的对话请求（国内版 2.185.0、国际版
// 2.181.0，见文件头），10-19 生产用国内版、国际版个人号逐项实测均 200（当时两域都是 2.161.0）：
//   - 官方对话请求不带 Origin / Referer / Accept-Language / X-CodeBuddy-Request / X-Machine-ID /
//     X-Session-ID，也不带 X-No-*（那几个只在登录前的 auth/state、auth/token 上发）。
//   - 账号头：Authorization、X-User-Id；企业号加 X-Enterprise-Id 与同值的 X-Tenant-Id，个人号
//     两个都不发；有部门全名时加 X-Department-Info；X-Domain 取登录域（国际版固定
//     www.workbuddy.ai），没有就不发。
//   - X-Agent-Intent=craft、X-Agent-Type=main（主对话）、X-Private-Data（见 privateDataValue）。
//   - X-Agent-Runtime=local-agent（见 agentRuntime）。
//   - UA、X-IDE-* 取桌面端传给内置 CLI 的值（见 defaultCLIUA、injectAttribution）；X-Product 是
//     请求框架给每个请求加的 deploymentType。
//   - Accept 与 8 个 X-Stainless-* 照 OpenAI SDK 的 buildHeaders 发（见 injectSDKHeaders）：官方对话
//     经 SDK 发出，这组头是 SDK 加的、出站适配器原样保留的。
//   - X-Device-Token：官方后台服务每次提问前加（图灵盾令牌）；网关在 Linux 做不出真令牌，只在
//     使用者填了 device_token 时照发（injectDeviceToken），没填不发。
//   - X-Moderation-Type：官方后台对云端 / 付费专家的对话加（shouldProtectSession）；网关只在
//     专家对话且该专家云端 / 付费时发（meta.Protected，见 MarketExpert.Protected），普通对话不带。
//
// clientIP 为本次请求的客户端 IP（按参数传递，不读共享字段——避免并发串扰）；
// PassthroughIP=false 或 clientIP 为空时不注入 IP 头。
// meta 为会话头族元数据，见 injectConversationHeaders。
func (c *Client) ChatHeaders(req *http.Request, a *auth.Auth, clientIP string, meta ChatMeta) {
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept-Encoding", acceptEncodingAxios)
	req.Header.Set("X-Requested-With", "XMLHttpRequest")
	req.Header.Set("User-Agent", c.userAgent(a))
	// AccessToken 加锁快照：keepalive 定时刷新会在 a.mu 内改写它，锁外直读构成数据竞争
	// （见 auth.AccessTokenValue 注释）。
	at := a.AccessTokenValue()
	if at != "" {
		req.Header.Set("Authorization", "Bearer "+at)
	}
	if a.UID != "" {
		req.Header.Set("X-User-Id", a.UID)
	}
	// 5.13.2 真机抓包与内置 CLI runIdentityHeaders()（模块 25255）：桌面端 ACP 主会话携带
	// X-Auth-Method: bearer 与 base64(JSON) 的 X-Userinfo（含 uin、可选 owner_uin、token_source）。
	// client_name="SaaS" 旧行为保持不发。
	if c.attributionClientName() != "SaaS" && at != "" && a.UID != "" {
		req.Header.Set("X-Auth-Method", "bearer")
		if ui := encodeChatUserinfo(a); ui != "" {
			req.Header.Set("X-Userinfo", ui)
		}
	}
	// 安全红线：绝不在 chat 请求里携带 X-Refresh-Token。
	// 企业号带企业 ID 与 cli2api、dsh-workbuddy-connect 的对话头一致；国际版企业号本仓库未实测。
	if a.IsEnterprise() {
		req.Header.Set("X-Enterprise-Id", a.EnterpriseID)
		req.Header.Set("X-Tenant-Id", a.EnterpriseID)
	}
	injectDepartment(req, a)
	if d := chatDomain(a); d != "" {
		req.Header.Set("X-Domain", d)
	}
	req.Header.Set("X-Agent-Intent", "craft")
	req.Header.Set("X-Agent-Type", "main")
	req.Header.Set("X-Agent-Runtime", agentRuntime)
	req.Header.Set("X-Agent-Core", agentCore)
	// 5.13.2 渲染进程 use-claw-control 对普通桌面本地任务设置 featureModule="local-task"，
	// 经 CLI resolveFeatureModule 写入 X-Feature-Module: local-task（实包与真机抓包双证）。
	// client_name="SaaS" 旧行为保持不发。
	if c.attributionClientName() != "SaaS" {
		req.Header.Set("X-Feature-Module", "local-task")
	}
	req.Header.Set("X-Private-Data", c.privateDataValue(a))
	req.Header.Set("X-Product", deploymentType)
	// 用量归属头（X-Agent-Purpose / X-IDE-*）、客户端身份头（X-Client-*）与 OpenAI SDK 的对话头
	// （Accept、X-Stainless-*）：默认都伪装官方桌面端；client_name="SaaS" 还原旧行为（见各自函数注释）。
	c.injectAttribution(req, a)
	c.injectClientIdentity(req, a)
	c.injectSDKHeaders(req, a)
	// X-Device-Token：官方后台服务每次提问前现取图灵盾设备令牌加在模型请求上；网关在 Linux
	// 做不出真令牌，只在使用者填了 device_token（账号 / config / 文件）时照发，没填就不发——
	// 对应官方「令牌和错误码都没有时都不发」的状态，不凭空造 X-Device-Token-Error。
	// ChatDeviceToken 是本地开关（默认 false）：官方桌面端 chat 链路的注入钩子是
	// buildVlmGatewayHeaders，本就不含设备头；只有使用者做 A/B 验证时才显式打开。
	if c.ChatDeviceToken {
		c.injectDeviceToken(req, a)
	}
	// X-Expert-Id 是官方专家插件激活时追加的内部请求头，专家团另带 X-Expert-Team-Task: true
	// （桌面端 applyPreparedExpertSettings：expertType === "team"）；普通对话都不带。
	if meta.ExpertID != "" {
		req.Header.Set("X-Expert-Id", meta.ExpertID)
		if meta.ExpertTeamTask {
			req.Header.Set("X-Expert-Team-Task", "true")
		}
	}
	// X-Moderation-Type: ["protected"]：官方后台对云端 / 付费专家的对话加（shouldProtectSession）；
	// 网关只在专家对话且该专家云端 / 付费时发（meta.Protected，见 MarketExpert.Protected）。普通对话不发。
	if meta.Protected {
		req.Header.Set("X-Moderation-Type", `["protected"]`)
	}
	// 客户端 IP 透传（仅 PassthroughIP=true 且本次请求带 IP）。
	c.injectClientIP(req, clientIP)
	// X-Conversation-ID 官方每条都发（值是整段对话不变的会话 id）。国际版不带一律 400
	// code=11128 "request illegal"（10-19 生产实测），国内版不带也能用，同样补上对齐官方。
	// 入站对话的 id 由 handler 定好（同一段对话不变，换号也不变，上游据此命中前缀缓存，
	// 见 session/convids.go）；调用方没给就新生成一个，形状同官方新会话的 id
	// （uuidv7()，带连字符的 36 位，见 docs/official-client.md）。
	if meta.ConversationID == "" {
		meta.ConversationID = session.NewUUIDv7()
	}
	// 会话头族（对话/请求/消息/链路），见 injectConversationHeaders。
	c.injectConversationHeaders(req, meta)
	// 两个形态的最后收敛（只做覆盖/删除，不动选号与流式链路）。
	// 调用方传入的会话键常是 32 位裸 hex（sessKey / RequestIDForKey），官方同字段是
	// 带连字符的 uuidv7，必须补上横线再发（只补横线，不改版本位）。
	if c.desktopProfile() {
		if id := meta.ConversationID; isHex32(id) {
			req.Header.Set("X-Conversation-ID", session.DashUUID(id))
		}
		c.applyDesktopChatHeaders(req, a)
	} else {
		c.applyLegacyChatHeaders(req, a)
	}
	// 出站身份（见 identity.go）：桌面端就是上面的形态，另外两套在它之上改差异。
	// 只改头，不动选号、体重写与流式链路。
	switch c.effectiveIdentity(a, meta) {
	case auth.ProductVSCode:
		c.applyVSCodeChatHeaders(req, a, meta)
	case auth.ProductCLI:
		c.applyCLIChatIdentity(req)
	}
}

// desktopProfile 当前用桌面端（5.13.2 / 5.12.5）形态；显式 "legacy" 回到旧形态（回滚对照用）。
func (c *Client) desktopProfile() bool {
	return !strings.EqualFold(strings.TrimSpace(c.Profile), "legacy")
}

// isHex32 32 位十六进制（UUID 去横线的形态）。
func isHex32(s string) bool {
	if len(s) != 32 {
		return false
	}
	for i := 0; i < len(s); i++ {
		switch ch := s[i]; {
		case ch >= '0' && ch <= '9', ch >= 'a' && ch <= 'f', ch >= 'A' && ch <= 'F':
		default:
			return false
		}
	}
	return true
}

// deriveAccountStableID 按 uid + 用途盐稳定派生 32 hex 标识：跨重启恒定、账号间互异、
// 同 uid 同用途幂等。盐里的项目缩写只参与哈希、不出站，产物与官方 UUID 在形态上不可区分。
func deriveAccountStableID(uid, purpose string) string {
	sum := sha256.Sum256([]byte("wb2a:" + purpose + ":" + uid))
	return hex.EncodeToString(sum[:16])
}

// applyDesktopChatHeaders 桌面端 chat 的收敛：官方不发的头一律删掉，再补 ACP 连接标识。
//
// 依据 2026-10-21 从 app.asar 提取的 buildVlmGatewayHeaders：chat 的注入钩子只有它，
// 设备身份三件套属于 WorkbuddyAuthStateHeaderProvider（只喂 auth-state 与签到），
// X-No-* 是插件域旧约定，官方 chat 全是「有值才设」。
func (c *Client) applyDesktopChatHeaders(req *http.Request, a *auth.Auth) {
	req.Header.Del("Origin")
	req.Header.Del("Referer")
	req.Header.Del("Accept-Language")
	req.Header.Del("X-Machine-ID")
	req.Header.Del("X-Session-ID")
	req.Header.Del("X-No-User-Id")
	req.Header.Del("X-No-Enterprise-Id")
	req.Header.Del("X-No-Department-Info")
	req.Header.Del("X-Custom-Channel-Id")
	req.Header.Del("X-Device-Id-List")
	if !c.ChatDeviceToken {
		req.Header.Del("X-Device-Token")
	}
	// ACP 连接标识：官方每连接一个 randomUUID()。这里按账号稳定派生（重连不换号），
	// 形态必须对齐带连字符的 UUID——裸 32 hex 与官方一眼可辨。
	if a != nil && a.UID != "" {
		req.Header.Set("acp-connection-id", uuidDashed(deriveAccountStableID(a.UID, "acp")))
	}
}

// applyLegacyChatHeaders legacy 形态：恢复停更前那套头（Origin/Referer/X-Machine-ID、
// X-Product=WorkBuddy、不带 X-Private-Data），只在 desktop 形态被上游拒绝时回滚对照。
func (c *Client) applyLegacyChatHeaders(req *http.Request, a *auth.Auth) {
	base := "https://www.codebuddy.cn"
	if a != nil && a.IsGlobal() {
		base = "https://www.workbuddy.ai"
	}
	req.Header.Set("Origin", base)
	req.Header.Set("Referer", base+"/")
	req.Header.Set("X-Product", "WorkBuddy")
	req.Header.Del("X-Private-Data")
	if a != nil && a.UID != "" {
		req.Header.Set("X-Machine-ID", deriveAccountStableID(a.UID, "machine"))
	}
}

// agentRuntime 对话和联网搜索的 X-Agent-Runtime：2.165.0 起每条都带（2.176.0 也带，11-16 核对），
// 取会话的 agentRuntime，两域桌面端（国内版 5.11.3、国际版 5.9.4）给本地对话（含专家对话）设的都是
// local-agent。国际版 5.8.4 内置的 2.161.0 没有这个头，网关 2026-10-31 随国际版换到 5.9.4 起两域都发。
const agentRuntime = "local-agent"

// agentCore 对话和联网搜索的 X-Agent-Core：内置 CLI 2.185.0（国内版 5.13.2、国际版 5.13.4 均内置）
// 在模型请求与 buildConversationHeaders 固定写入 "agent-cli"。
const agentCore = "agent-cli"

// chatDomain chat 出站的 X-Domain：国际版固定 www.workbuddy.ai（与国际版登录域相同，不回退
// 登录会话原值——对齐 intl 项目出站头）；国内版取登录域，没有就不发。
func chatDomain(a *auth.Auth) string {
	if a.IsGlobal() {
		return "www.workbuddy.ai"
	}
	return a.DomainValue()
}

// privateDataValue X-Private-Data 取值，告诉上游这段对话能不能拿去做模型优化。默认一律
// "true"（不允许）。两域内置 CLI 在用户没动过「模型优化」开关时按产品开关
// DefaultModelOptimizationOff 算：国际版 5.9.4 包里是 true，个人版、企业版都发 "true"，和网关的默认
// 一样；国内版 5.11.3 包里是 false，个人版发 "false"、企业版发 "true"，所以对国内版来说网关的默认
// 等于用户在桌面端手动关了这个开关（2.176.0 的 getCustomHeaders + applyPrivateDataHeaderPolicy
// 算法与 2.165.0 相同，11-16 核对）。2026-10-28 用户定：默认仍不允许。
// upstream.model_optimization 打开后个人版发 "false"；企业版（有企业 id，或账号类型是 ultimate /
// exclusive，同官方 isEnterpriseEditionAccount）仍发 "true"，和官方没动过开关时一样。
func (c *Client) privateDataValue(a *auth.Auth) string {
	if c != nil && c.ModelOptimization.Load() && isPersonalEdition(a.EnterpriseID, a.AccountTypeValue()) {
		return "false"
	}
	return "true"
}

// injectConversationHeaders 注入官方客户端会话头族（issue #35 后台聚合），各司其职：
//   - X-Conversation-ID：会话级（ChatHeaders 已保证非空：客户端给的会话 id、派生的或新生成的）。
//   - X-Conversation-Request-ID：**对话轮级聚合主键**，必发。一次 user send 内的
//     所有 tool call/重试/换号/降级复用同一个 → 后台按它聚合成一条（不再碎片化）。
//   - X-Conversation-Message-ID = X-Request-ID：消息级，每条独立（去掉连字符的 UUID v7）。
//   - X-Trace-ID：入站透传或 = conversationRequestID。
//   - 链路族：X-B3-TraceId / X-B3-SpanId / X-B3-Sampled，外加官方同发的 W3C traceparent
//     与单行 b3（同一组 trace/span id）。B3 规范只认 16/32 hex TraceId 与 16 hex SpanId；
//     入站 conversationRequestID 非法时 TraceId 回落 messageID（恒 32 hex），SpanId 每条消息
//     随机新生成。traceparent 只认 32 位小写 hex，16 位的左补零。
//
// 官方 5.13.2 内置 CLI 对主会话（!parentSessionId）在每轮将 session.meta.rootRequestId 置为
// conversationRequestId，并经 resolveRootRequestId 发出 X-Root-Request-ID（与 X-Conversation-Request-ID 同值）。
func (c *Client) injectConversationHeaders(req *http.Request, meta ChatMeta) {
	convReqID := meta.ConversationRequestID
	if convReqID == "" {
		// 零值 meta（直接调 injectConversationHeaders 的测试）也要保证聚合主键必发：
		// 本级补一个，ChatHeaders 已生成稳定的不走到这里。
		convReqID = session.NewUUIDv7Hex()
	}
	// 消息 id 同官方 uuidv7() 去掉连字符；span id 是链路自己的随机 16 位（UUID v7 的前 16 位是
	// 时间戳，截它当 span id 会让同一毫秒的两条消息撞上）。
	// 官方 withModelMessageCorrelation 把同一个消息 id 同时写进 X-Conversation-Message-ID
	// 与 X-Request-ID（docs/official-client.md「对话请求另有这些头和字段」），两者同值是
	// 官方形态，不是偷懒复用。调用方已预生成（meta.MessageID）时直接复用，确保与
	// extra_vars.harnessMetadata 的 previous 同源、同轮重试换号也不改。
	messageID := meta.MessageID
	if messageID == "" {
		messageID = session.NewUUIDv7Hex()
	}
	if meta.ConversationID != "" {
		req.Header.Set("X-Conversation-ID", meta.ConversationID)
	}
	req.Header.Set("X-Conversation-Request-ID", convReqID)
	if c.attributionClientName() != "SaaS" {
		req.Header.Set("X-Root-Request-ID", convReqID)
	}
	req.Header.Set("X-Conversation-Message-ID", messageID)
	req.Header.Set("X-Request-ID", messageID)
	traceID := meta.TraceID
	if traceID == "" {
		traceID = convReqID
	}
	req.Header.Set("X-Trace-ID", traceID)
	b3Trace := convReqID
	if !validTraceID(b3Trace) {
		b3Trace = messageID // 非法 B3 TraceId → 回落恒 32 hex 的消息级 ID
	}
	spanID := session.NewMessageID()[:16]
	req.Header.Set("X-B3-TraceId", b3Trace)
	req.Header.Set("X-B3-SpanId", spanID)
	// 父跨度：单跳请求没有真正的父，官方桌面端仍会带这个头，缺了就少一个特征。
	req.Header.Set("X-B3-ParentSpanId", spanID)
	req.Header.Set("X-B3-Sampled", "1")
	w3cTrace := strings.ToLower(b3Trace)
	if len(w3cTrace) == 16 {
		w3cTrace = strings.Repeat("0", 16) + w3cTrace
	}
	req.Header.Set("traceparent", "00-"+w3cTrace+"-"+spanID+"-01")
	req.Header.Set("b3", strings.ToLower(b3Trace)+"-"+spanID+"-1")
	if c.attributionClientName() != "SaaS" {
		if bag := buildChatBaggage(meta.ConversationID, convReqID, meta.ClientSendTime); bag != "" {
			req.Header.Set("baggage", bag)
		}
	}
}

// encodeChatUserinfo 按官方内置 CLI 模块 25255 runIdentityHeaders() 构造 X-Userinfo 的 base64 值：
// 键顺序对齐 JS 字面量 { uin, [owner_uin], token_source: "bearer" }。
func encodeChatUserinfo(a *auth.Auth) string {
	if a == nil || a.UID == "" {
		return ""
	}
	type userinfoPayload struct {
		UIN         string `json:"uin"`
		OwnerUIN    string `json:"owner_uin,omitempty"`
		TokenSource string `json:"token_source"`
	}
	raw, err := json.Marshal(userinfoPayload{UIN: a.UID, OwnerUIN: a.EnterpriseID, TokenSource: "bearer"})
	if err != nil {
		return ""
	}
	return base64.StdEncoding.EncodeToString(raw)
}

const maxBaggageBytes = 8192

// buildChatBaggage 构造官方桌面端 5.13.x 对话请求的 W3C baggage 头。
func buildChatBaggage(convID, convReqID string, clientSendTimeMs int64) string {
	if clientSendTimeMs <= 0 {
		clientSendTimeMs = time.Now().UnixMilli()
	}
	parts := make([]string, 0, 8)
	parts = append(parts, "buddyId=", "buddyName=")
	if isLowerHex32(convReqID) {
		parts = append(parts, "workbuddy.prompt_request_id="+convReqID)
	}
	parts = append(parts, "workbuddy.client_send_time="+strconv.FormatInt(clientSendTimeMs, 10))
	if convID != "" {
		parts = append(parts, "codebuddy.session_id="+encodeBaggageValue(convID))
	}
	parts = append(parts, "workbuddy.client_platform=pc")
	if convReqID != "" {
		parts = append(parts, "codebuddy.conversation_request_id="+encodeBaggageValue(convReqID))
	}
	parts = append(parts, "x-agent-intent=craft")
	bag := strings.Join(parts, ",")
	if len(bag) > maxBaggageBytes {
		return ""
	}
	return bag
}

func isLowerHex32(s string) bool {
	if len(s) != 32 {
		return false
	}
	for i := 0; i < 32; i++ {
		ch := s[i]
		if (ch < '0' || ch > '9') && (ch < 'a' || ch > 'f') {
			return false
		}
	}
	return true
}

// encodeBaggageValue 复刻 JS encodeURIComponent（W3C baggage 键值编码）。
func encodeBaggageValue(s string) string {
	const upperHex = "0123456789ABCDEF"
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') ||
			c == '-' || c == '_' || c == '.' || c == '!' || c == '~' || c == '*' || c == '\'' || c == '(' || c == ')' {
			b.WriteByte(c)
		} else {
			b.WriteByte('%')
			b.WriteByte(upperHex[c>>4])
			b.WriteByte(upperHex[c&0x0f])
		}
	}
	return b.String()
}

// validTraceID 判断 B3 TraceId 是否合法：16 或 32 位 hex（大小写均可）。
// 官方客户端生成的 conversationRequestId 是 32 位 hex（UUID 去横线），入站透传值
// 可能是任意形状（含横线/超长/非 hex），直接塞进 B3 头会破坏链路关联（issue #35）。
func validTraceID(s string) bool {
	if len(s) != 16 && len(s) != 32 {
		return false
	}
	for i := 0; i < len(s); i++ {
		ch := s[i]
		if (ch < '0' || ch > '9') && (ch < 'a' || ch > 'f') && (ch < 'A' || ch > 'F') {
			return false
		}
	}
	return true
}

// attributionClientName 生效的用量归属名：ClientName 非空取之；
// 空默认 "WorkBuddy"（伪造官方桌面端指纹；显式配 "SaaS" 可还原旧行为）。
func (c *Client) attributionClientName() string {
	if c != nil && c.ClientName != "" {
		return c.ClientName
	}
	return "WorkBuddy"
}

// injectAttribution 注入用量归属头（X-Agent-Purpose / X-IDE-*）。仅在 chat/completions 路径生效
// （ChatHeaders 调用；X-Product 由 ChatHeaders 自己设）。
//
// 默认（ClientName 空）同官方桌面端：X-Agent-Purpose="conversation"，X-IDE-Name / X-IDE-Type
// 为桌面端传给 CLI 的 IDE_TYPE "WorkBuddy"，X-IDE-Version 为桌面端版本。显式 ClientName="SaaS"
// 还原旧行为（不设 X-Agent-Purpose 与 X-IDE-*）；配其他值则 X-IDE-Name / X-IDE-Type 跟随该值。
func (c *Client) injectAttribution(req *http.Request, a *auth.Auth) {
	name := c.attributionClientName()
	if name == "SaaS" {
		return
	}
	req.Header.Set("X-Agent-Purpose", "conversation")
	req.Header.Set("X-IDE-Name", name)
	req.Header.Set("X-IDE-Type", name)
	req.Header.Set("X-IDE-Version", c.clientVersion(a))
}

// clientPlatform 复刻官方桌面端 5.11.x（app/main/client-identity.js 的 toWorkbuddyClientPlatform）：
// 把设备平台映射为 X-Client-Platform（darwin → macos，与 deviceOS 同源）。
func clientPlatform(platform string) string {
	p := strings.ToLower(platform)
	switch {
	case strings.Contains(p, "mac") || strings.Contains(p, "darwin"):
		return "macos"
	case strings.Contains(p, "win"):
		return "windows"
	case strings.Contains(p, "linux"):
		return "linux"
	default:
		return ""
	}
}

// injectClientIdentity 注入官方桌面端 5.11.3（国内版，5.12.3 及以后沿用）/ 5.11.4（国际版）起对第一方来源统一追加的
// 客户端身份头：X-Client-Version、X-Client-Platform、X-Client-Product。
// 依据（实包核对 app/main/client-identity.js、index.js、server.js、proxy-env2.js、sidecar-manager.js）：
//   - X-Client-Version：桌面端版本（c.clientVersion(a)）；
//   - X-Client-Platform：设备平台（darwin → macos）；
//   - X-Client-Product：product.json 的 applicationName（国内版 WorkBuddy、国际版 workbuddy-ai），
//     不是 productName，也不是缺配置时的回退值 workbuddy-desktop。
//
// 仅在目标头为空时写入（对齐官方 proxy-env2.js 与 CLI CustomHeadersProvider 的不覆盖语义），
// 不覆盖小程序与官网网页自身的身份头；client_name="SaaS"（旧行为）不伪装桌面端，不注入。
func (c *Client) injectClientIdentity(req *http.Request, a *auth.Auth) {
	if c.attributionClientName() == "SaaS" {
		return
	}
	if req.Header.Get("X-Client-Version") == "" {
		if v := c.clientVersion(a); v != "" {
			req.Header.Set("X-Client-Version", v)
		}
	}
	if req.Header.Get("X-Client-Platform") == "" {
		if p := clientPlatform(deviceOS); p != "" {
			req.Header.Set("X-Client-Platform", p)
		}
	}
	if req.Header.Get("X-Client-Product") == "" {
		req.Header.Set("X-Client-Product", applicationNameFor(a))
	}
}

// injectSDKHeaders 注入官方对话经 OpenAI SDK 发出时 SDK 自带的头：Accept 与 8 个 X-Stainless-*。
// 官方内置 CLI 用 OpenAI SDK 的 fetch 适配器发对话，SDK buildHeaders 给每个请求加 Accept:
// application/json（chat/completions 不是二进制端点，走默认 Accept；这版 SDK 流式也不改 Accept，
// 由请求体 stream:true 决定流式）与这组 X-Stainless-* 指纹头，适配器只删 authorization 与
// user-agent，其余原样发出。取值见 stainless* 常量；OS / Arch 由设备指纹（deviceOS / deviceArch）
// 按 SDK 的 normalizePlatform / normalizeArch 映射而来，与 desktop.go 的设备信息同源，不会自相矛盾；
// Runtime-Version 取对应域桌面端 Electron 内置的 Node 版本。
//
// client_name="SaaS"（旧行为）不伪装桌面端：不发 X-Stainless-*，Accept 保持 1.x 起的两值。
func (c *Client) injectSDKHeaders(req *http.Request, a *auth.Auth) {
	if c.attributionClientName() == "SaaS" {
		req.Header.Set("Accept", "application/json, text/event-stream")
		return
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("X-Stainless-Retry-Count", stainlessRetryCount)
	req.Header.Set("X-Stainless-Timeout", stainlessTimeout)
	req.Header.Set("X-Stainless-Lang", "js")
	req.Header.Set("X-Stainless-Package-Version", stainlessPackageVersionFor(a))
	req.Header.Set("X-Stainless-OS", stainlessOS(deviceOS))
	req.Header.Set("X-Stainless-Arch", stainlessArch(deviceArch))
	req.Header.Set("X-Stainless-Runtime", "node")
	req.Header.Set("X-Stainless-Runtime-Version", nodeRuntimeVersion(a))
}

// nodeRuntimeVersion 本次对话 X-Stainless-Runtime-Version 的取值：按账号域取桌面端 Electron 的 Node 版本。
func nodeRuntimeVersion(a *auth.Auth) string {
	if a != nil && a.IsGlobal() {
		return nodeRuntimeVersionGlobal
	}
	return nodeRuntimeVersionCN
}

// stainlessPackageVersionFor 本次对话 X-Stainless-Package-Version 的取值：按账号域取内置 CLI 的 SDK 版本。
// 2026-12-14 起两域都为 7.39.0（5.12.3 国内版 7.39.0 / 国际版 6.25.0 的旧差异已消失）。
func stainlessPackageVersionFor(a *auth.Auth) string {
	if a != nil && a.IsGlobal() {
		return stainlessPackageVersionGlobal
	}
	return stainlessPackageVersionCN
}

// stainlessOS 复刻 OpenAI SDK 的 normalizePlatform（lazy-lite-wb/3043）：把 Node 的 process.platform
// 映射成 X-Stainless-OS。设备指纹是 darwin（→ MacOS），这里一并覆盖桌面端可能的取值，换指纹时跟着变。
func stainlessOS(platform string) string {
	switch strings.ToLower(platform) {
	case "darwin":
		return "MacOS"
	case "win32":
		return "Windows"
	case "linux":
		return "Linux"
	case "freebsd":
		return "FreeBSD"
	case "openbsd":
		return "OpenBSD"
	case "":
		return "Unknown"
	default:
		return "Other:" + strings.ToLower(platform)
	}
}

// stainlessArch 复刻 OpenAI SDK 的 normalizeArch（lazy-lite-wb/3043）：把 Node 的 process.arch
// 映射成 X-Stainless-Arch。设备指纹是 arm64（→ arm64）。
func stainlessArch(arch string) string {
	switch arch {
	case "x32":
		return "x32"
	case "x64", "x86_64":
		return "x64"
	case "arm":
		return "arm"
	case "arm64", "aarch64":
		return "arm64"
	case "":
		return "unknown"
	default:
		return "other:" + arch
	}
}

// injectClientIP 在 PassthroughIP 开启时把 clientIP 参数透传给上游（三等价头）。
func (c *Client) injectClientIP(req *http.Request, clientIP string) {
	if c == nil || !c.PassthroughIP || clientIP == "" {
		return
	}
	req.Header.Set("X-Forwarded-For", clientIP)
	req.Header.Set("X-Real-IP", clientIP)
	req.Header.Set("X-Client-IP", clientIP)
}

// ExtractClientIP 从入站请求提取客户端 IP 首段（X-Forwarded-For 首段，回落 X-Real-IP）。
func ExtractClientIP(r *http.Request) string {
	if r == nil {
		return ""
	}
	if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
		for i := 0; i < len(xff); i++ {
			if xff[i] == ',' {
				return strings.TrimSpace(xff[:i])
			}
		}
		return strings.TrimSpace(xff)
	}
	if real := strings.TrimSpace(r.Header.Get("X-Real-IP")); real != "" {
		return real
	}
	return ""
}

// BillingHeaders 桌面端后台服务经请求框架发的请求（上报）的请求头：官方请求框架的形状
// （frameworkHeaders）+ 后台服务的 UA。积分、签到不走这里，见 authServiceHeaders。
func (c *Client) BillingHeaders(req *http.Request, a *auth.Auth) {
	c.frameworkHeaders(req, a, c.daemonUserAgent(a))
}

// axiosUserAgent 桌面端后台进程打包的 axios（1.16.1）不设 UA 时自带的 User-Agent。AuthService 的积分、
// 签到和容量排队的查询、取消都是它。
const axiosUserAgent = "axios/1.16.1"

// authServiceHeaders 桌面端后台服务 AuthService 发的请求（积分查询的汇总与两个逐包列表、企业用量、
// 签到状态与签到）的请求头。官方这几个请求不走请求框架，用 AuthService 自己的 axios 实例
// （authority-snapshot.js 的 get http：axios.create，keepAlive、proxy:false），头只有 buildHeaders 的
// Accept: application/json、Authorization、Content-Type: application/json、X-User-Id（没有 uid 时是
// 空串）、企业号的 X-Enterprise-Id 与同值的 X-Tenant-Id、X-Domain，加上拦截器补的 X-Request-ID 和
// axios 自带的 User-Agent、Accept-Encoding；没有请求框架的 X-Requested-With、X-Product、
// X-Department-Info。积分查询另带 Accept-Language、签到另带 X-Device-Token，由调用方加。
//
// 5.8.3 起就是这样（2026-10-31 读 5.8.3、5.9.4 安装包核对，同类项目 misakano7545/workbuddy2api-panel
// 的真机抓包里这几个请求的 UA 也是 axios/1.16.1）；1.8.0 及以前网关按请求框架发（BillingHeaders）。
// config user_agent 显式覆盖照样生效；client_name="SaaS"（旧行为）时同以前不带 UA。
func (c *Client) authServiceHeaders(req *http.Request, a *auth.Auth) {
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Accept-Encoding", acceptEncodingAxios)
	req.Header.Set("Content-Type", "application/json")
	// AuthService 自己的 axios 实例不经 CommonHeaderHttpInterceptor，X-Request-ID 由统一出站头
	// 提供者 tls-verification.js 的 generateRequestId 生成：randomBytes(16).toString("hex")，
	// 不是 UUID v4（与请求框架的 CommonHeaderHttpInterceptor 不同）。
	req.Header.Set("X-Request-ID", session.NewMessageID())
	switch {
	case c != nil && c.UserAgent != "":
		req.Header.Set("User-Agent", c.UserAgent)
	case c.attributionClientName() != "SaaS":
		req.Header.Set("User-Agent", axiosUserAgent)
	}
	if at := a.AccessTokenValue(); at != "" {
		req.Header.Set("Authorization", "Bearer "+at)
	}
	req.Header.Set("X-User-Id", a.UID)
	if a.IsEnterprise() {
		req.Header.Set("X-Enterprise-Id", a.EnterpriseID)
		req.Header.Set("X-Tenant-Id", a.EnterpriseID)
	}
	if d := chatDomain(a); d != "" {
		req.Header.Set("X-Domain", d)
	}
}

// 国际版签到桌面端画像：2026-12-16 官方 WorkBuddy AI 5.12.5 国际版抓包（ithtelab/workbuddy-manager
// 同源记录）。版本号、Chrome、Electron 必须成套用——单独换版本号会拼出「旧版本 + 新内核」的矛盾指纹。
const (
	globalCheckinClientVersion   = "5.12.5"
	globalCheckinChromeVersion   = "138.0.7204.251"
	globalCheckinElectronVersion = "37.10.3"
)

// globalCheckinUA 国际版签到的完整 Electron 桌面 UA（Windows 形态，抓包原值）。
func globalCheckinUA() string {
	return "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) " +
		"WorkBuddyAI/" + globalCheckinClientVersion + " workbuddy-ai/" + globalCheckinClientVersion +
		" Chrome/" + globalCheckinChromeVersion + " Electron/" + globalCheckinElectronVersion + " Safari/537.36"
}

// withCheckinDesktopProfile 国际版签到（状态查询与签到本身）改用桌面端抓包形态：Electron UA 与
// X-Client-Version / X-Client-Platform / X-Client-Product 三件套；国内版沿用 AuthService 那组不变。
// 显式配了 user_agent 或 client_name="SaaS" 时不覆盖 UA（X-Client-* 仍按 manager 抓包照发）。
func (c *Client) withCheckinDesktopProfile(a *auth.Auth) func(*http.Request) {
	return func(req *http.Request) {
		if a == nil || !a.IsGlobal() {
			return
		}
		req.Header.Set("X-Client-Version", globalCheckinClientVersion)
		req.Header.Set("X-Client-Platform", "windows")
		req.Header.Set("X-Client-Product", "workbuddy-ai")
		if (c == nil || c.UserAgent == "") && c.attributionClientName() != "SaaS" {
			req.Header.Set("User-Agent", globalCheckinUA())
		}
	}
}

// RefreshHeaders 刷新令牌的请求头（X-Refresh-Token 只允许出现在这里）。官方后台服务的 refreshSession
// （内置 CLI 里也有同一份）：请求框架的头 + X-Domain（登录域，没有就用产品入口域）+ X-Refresh-Token +
// X-Auth-Refresh-Source: plugin，UA 见 refreshUserAgent。官方另带的链路头（X-Trace-ID、b3、X-B3-*）由
// RefreshToken 按这次刷新的根 span 补上（trace.go）。
func (c *Client) RefreshHeaders(req *http.Request, a *auth.Auth) {
	c.frameworkHeaders(req, a, c.refreshUserAgent(a))
	d := chatDomain(a)
	if d == "" {
		d = "www.workbuddy.cn" // 国内版产品入口 https://www.workbuddy.cn 的 authority
	}
	req.Header.Set("X-Domain", d)
	req.Header.Set("X-Refresh-Token", a.RefreshToken)
	req.Header.Set("X-Auth-Refresh-Source", "plugin")
}

// uuidDashed 把 32 位 hex 转成 UUID v4 文本形态（8-4-4-4-12）。
//
// 只插横线不够：官方所有 ID 都出自 crypto.randomUUID()，第 13 位恒为 "4"
// （版本位）、第 17 位恒为 8/9/a/b（变体位）。裸 hex 加横线会产出
// "…-cd98-4a67-…" 这种版本位乱跳的值，一条正则就能和官方区分开。
func uuidDashed(h string) string {
	if len(h) != 32 {
		return h
	}
	b := []byte(h)
	b[12] = '4'
	// 变体位：保留低 2 bit 熵，高位固定为 10b（即 8/9/a/b）。
	i := strings.IndexByte("0123456789abcdef", b[16])
	if i < 0 {
		i = 0
	}
	b[16] = "89ab"[i&0x3]
	return string(b[0:8]) + "-" + string(b[8:12]) + "-" + string(b[12:16]) + "-" + string(b[16:20]) + "-" + string(b[20:32])
}
