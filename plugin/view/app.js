(() => {
  const SVG_NS = "http://www.w3.org/2000/svg";
  const byId = id => document.getElementById(id);

  const VIEW_IDS = ["boot-view", "onboarding-view", "workspace-view"];
  const TABS = ["overview", "accounts", "proxy", "storage"];
  const DOCK_BREAKPOINT = 960;
  const IDLE_POLL_MS = 60000;
  const TRANSITIONAL_POLL_MS = 2000;
  const QR_POLL_MS = 2000;
  const REFRESH_EVENTS = new Set(["plugin.status.changed", "morning.config.changed", "morning.resync"]);

  const ICON_SVG_DEFS = {
    user: [
      "M19 21v-2a4 4 0 0 0-4-4H9a4 4 0 0 0-4 4v2",
      { tag: "circle", cx: 12, cy: 7, r: 4 },
    ],
    bot: [
      "M12 8V4H8",
      { tag: "rect", x: 4, y: 8, width: 16, height: 12, rx: 2 },
      "M2 14h2M20 14h2M15 13v2M9 13v2",
    ],
    globe: [
      { tag: "circle", cx: 12, cy: 12, r: 10 },
      "M12 2a14.5 14.5 0 0 0 0 20 14.5 14.5 0 0 0 0-20M2 12h20",
    ],
    link: [
      "M10 13a5 5 0 0 0 7.54.54l3-3a5 5 0 0 0-7.07-7.07l-1.72 1.71",
      "M14 11a5 5 0 0 0-7.54-.54l-3 3a5 5 0 0 0 7.07 7.07l1.71-1.71",
    ],
    key: [
      "M2.586 17.414A2 2 0 0 0 2 18.828V21a1 1 0 0 0 1 1h3a1 1 0 0 0 1-1v-1a1 1 0 0 1 1-1h1a1 1 0 0 0 1-1v-1a1 1 0 0 1 1-1h.172a2 2 0 0 0 1.414-.586l.814-.814a6.5 6.5 0 1 0-4-4z",
      { tag: "circle", cx: 16.5, cy: 7.5, r: 0.5, fill: "currentColor" },
    ],
  };

  /* ---------------- Lightweight EN / ZH-Hans i18n ---------------- */

  function normalizeLocale(raw) {
    const candidate = String(
      raw ||
      window.morning?.context?.locale ||
      (typeof navigator !== "undefined" ? navigator.language : "") ||
      "en",
    ).trim();
    return candidate.toLowerCase().startsWith("zh") ? "zh-Hans" : "en";
  }

  let currentLocale = normalizeLocale();

  const STATIC_COPY = {
    en: {
      "boot.loading": "Loading Telegram status…",
      "boot.failed": "Failed to load",
      "boot.copyDetails": "Copy Details",
      "common.retry": "Retry",
      "common.details": "Details",
      "common.collapse": "Collapse",
      "common.refresh": "Refresh",
      "common.cancel": "Cancel",
      "common.done": "Done",
      "common.manualCopyAria": "Manual copy",
      "onboarding.installTitle": "Install Telegram Engine",
      "onboarding.missingDesc": "Standalone local engine that connects your Telegram personal accounts and bots to morning",
      "onboarding.targetVersion": "Target Version",
      "onboarding.manualSummary": "Manual Installation",
      "onboarding.pathsHeading": "Standard Installation Paths (in search order)",
      "onboarding.pathPrimary": "Preferred",
      "onboarding.pathDefault": "Default",
      "onboarding.pathFallback": "Fallback",
      "onboarding.pathInEnv": "in PATH",
      "onboarding.checkCmdHeading": "Terminal Verification Command",
      "onboarding.copyCmd": "Copy Command",
      "onboarding.installBtn": "Install",
      "onboarding.recheckBtn": "Re-check",
      "nav.ariaLabel": "Telegram navigation",
      "nav.openMenuAria": "Open menu",
      "nav.menu": "Menu",
      "tab.overview": "Overview",
      "tab.accounts": "Accounts",
      "tab.proxy": "Proxy",
      "tab.storage": "Storage",
      "engine.reading": "Loading engine",
      "engine.notChecked": "Not checked yet",
      "engine.minVersionFallback": "Installed engine version is below the minimum required by this plugin. Please update for full compatibility.",
      "engine.minVersionAction": "Update Engine",
      "engine.checkUpdate": "Check for Updates",
      "engine.updateBtn": "Update Engine",
      "version.cardTitle": "Engine Version",
      "daemon.cardTitle": "Telegram Engine",
      "daemon.subtitle": "Standalone local engine managed by this plugin",
      "daemon.detailsSummary": "Phase, socket & local data directory",
      "daemon.digestWarnTitle": "Plugin package digest changed (digestMismatch)",
      "daemon.digestWarnDesc": 'Approve the updated plugin version in morning\'s plugin details, or click "Restart" to reload the service.',
      "daemon.copyFailure": "Copy Diagnostic",
      "daemon.unreachableDefault": "Engine control socket is currently unreachable. Please refresh shortly or restart the service.",
      "path.ariaLabel": "Engine connection pipeline",
      "path.accountsCap": "Telegram Accounts",
      "path.morningAuto": "Connects automatically when accounts run",
      "overviewStorage.cardTitle": "Local Storage",
      "overviewStorage.loading": "Loading storage stats…",
      "overviewStorage.manageBtn": "Manage Storage",
      "overviewAccounts.cardTitle": "Accounts",
      "overviewAccounts.manageBtn": "Manage Accounts",
      "overviewProxy.configureBtn": "Configure",
      "action.start": "Start",
      "action.restart": "Restart",
      "action.stop": "Stop",
      "kv.phase": "Phase",
      "kv.desired": "Desired State",
      "kv.restarts": "Restarts",
      "kv.started": "Started At",
      "kv.control": "Socket",
      "kv.morning": "morning Connection",
      "kv.datadir": "Data Directory",
      "accounts.sectionTitle": "Telegram Accounts",
      "accounts.subtitle": "Connect personal accounts and bots to morning",
      "accounts.addBtn": "Add Account",
      "wizard.ariaLabel": "Add Telegram Account",
      "wizard.tablistAria": "Sign-in method",
      "wizard.closeAria": "Close wizard",
      "wizard.tabBot": "Bot",
      "wizard.tabQR": "Personal QR",
      "wizard.tabPhone": "Personal Phone",
      "wizard.botDesc": "Enter the Bot Token from @BotFather. The token is passed only over redacted stdin and never written to logs or command arguments.",
      "wizard.botTokenLabel": "Bot Token",
      "wizard.labelOptional": "Label (optional)",
      "wizard.botLabelPlaceholder": "e.g. Ops Notify Bot",
      "wizard.personalLabelPlaceholder": "Personal account label",
      "wizard.verifyToken": "Verify Token",
      "wizard.confirmAddBot": "Add Bot",
      "wizard.qrDesc": "Scan the offline QR code rendered locally in your browser using the Telegram mobile app. No external QR services are called.",
      "wizard.generateQR": "Generate Login QR",
      "wizard.qrAria": "Telegram login QR code",
      "wizard.qrWaiting": "Waiting for mobile scan confirmation…",
      "wizard.qrAutoRefresh": "QR code refreshes automatically when expired",
      "wizard.qrStep1": "Open Telegram on your phone",
      "wizard.qrStep2": "Settings › Devices › Link Desktop Device",
      "wizard.qrStep3": "Scan the QR code above",
      "wizard.qrRefresh": "Refresh Now",
      "wizard.cancelLogin": "Cancel Login",
      "wizard.phoneDesc": "Sign in with an international phone number (e.g. +12025550100). If email binding or paid SMS is required, switch to QR login.",
      "wizard.phoneLabel": "Phone Number",
      "wizard.sendCode": "Send Code",
      "wizard.phoneDisplayPrefix": "Phone",
      "wizard.changePhone": "Change Number",
      "wizard.codePlaceholder": "Enter verification code",
      "wizard.submitCode": "Submit Code",
      "wizard.resend": "Resend",
      "wizard.switchToQR": "Use QR Login",
      "wizard.twofaTitle": "Two-Factor Authentication (2FA) Required",
      "wizard.twofaPlaceholder": "Enter Telegram 2FA password",
      "wizard.verifySignIn": "Verify & Sign In",
      "proxy.sectionTitle": "Network Proxy",
      "proxy.desc": 'All Telegram accounts share this proxy configuration. Saved passwords and secrets are never echoed; click "Test Connection" to check reachability and latency.',
      "proxy.modeLabel": "Proxy Mode",
      "proxy.optSystem": "System Proxy (default)",
      "proxy.optDirect": "Direct",
      "proxy.optSocks5": "SOCKS5",
      "proxy.optHttp": "HTTP / CONNECT",
      "proxy.optMtproxy": "MTProxy (Personal MTProto only)",
      "proxy.mtproxyNote": "MTProxy only supports personal MTProto accounts. Bot HTTPS accounts will fail when MTProxy is selected.",
      "proxy.hostLabel": "Host",
      "proxy.portLabel": "Port",
      "proxy.usernameLabel": "Username (optional)",
      "proxy.usernamePlaceholder": "Leave blank if not required",
      "proxy.passwordLabel": "Password (optional)",
      "proxy.secretLabel": "MTProxy Secret",
      "proxy.saveBtn": "Save Settings",
      "proxy.testBtn": "Test Connection",
      "storage.sectionTitle": "Storage & Cleanup",
      "storage.summaryDesc": "View local database and media cache usage across accounts.",
      "storage.cleanSectionTitle": "Cache Cleanup",
      "storage.total": "Total Usage",
      "storage.db": "Database",
      "storage.media": "Media Cache",
      "storage.cleanTarget": "Cleanup Target",
      "storage.targetMedia": "Media Cache (keep metadata)",
      "storage.targetTemp": "Temporary Files",
      "storage.cleanAccount": "Account",
      "storage.allAccounts": "All Accounts",
      "storage.olderThanDays": "Older Than Days (optional)",
      "storage.daysPlaceholder": "0 for all",
      "storage.cleanBtn": "Clean Now",
    },
    "zh-Hans": {
      "boot.loading": "正在读取 Telegram 状态…",
      "boot.failed": "读取失败",
      "boot.copyDetails": "复制详情",
      "common.retry": "重试",
      "common.details": "详情",
      "common.collapse": "收起",
      "common.refresh": "刷新",
      "common.cancel": "取消",
      "common.done": "完成",
      "common.manualCopyAria": "手动复制",
      "onboarding.installTitle": "安装 Telegram 引擎",
      "onboarding.missingDesc": "引擎独立运行在本机，将 Telegram 个人号与 Bot 接入 morning",
      "onboarding.targetVersion": "目标版本",
      "onboarding.manualSummary": "手动安装",
      "onboarding.pathsHeading": "标准安装路径（按优先级查找）",
      "onboarding.pathPrimary": "首选路径",
      "onboarding.pathDefault": "默认路径",
      "onboarding.pathFallback": "环境回退",
      "onboarding.pathInEnv": "（PATH 中）",
      "onboarding.checkCmdHeading": "终端检查命令",
      "onboarding.copyCmd": "复制命令",
      "onboarding.installBtn": "安装",
      "onboarding.recheckBtn": "重新检查",
      "nav.ariaLabel": "Telegram 导航",
      "nav.openMenuAria": "打开菜单",
      "nav.menu": "菜单",
      "tab.overview": "概览",
      "tab.accounts": "账号管理",
      "tab.proxy": "网络代理",
      "tab.storage": "存储与清理",
      "engine.reading": "引擎读取中",
      "engine.notChecked": "尚未检查更新",
      "engine.minVersionFallback": "当前引擎版本低于插件最低要求，请升级以保证功能兼容。",
      "engine.minVersionAction": "更新引擎",
      "engine.checkUpdate": "检查更新",
      "engine.updateBtn": "更新引擎",
      "version.cardTitle": "引擎版本",
      "daemon.cardTitle": "Telegram 引擎",
      "daemon.subtitle": "独立运行在本机的程序，由这个插件管理",
      "daemon.detailsSummary": "运行阶段、控制通道与本地数据目录",
      "daemon.digestWarnTitle": "插件包摘要已变更（digestMismatch）",
      "daemon.digestWarnDesc": "请先在 morning 插件详情页审批新版本，或点击「重启」重新加载服务。",
      "daemon.copyFailure": "复制诊断",
      "daemon.unreachableDefault": "引擎控制通道暂不可达，请稍候刷新或重启服务。",
      "path.ariaLabel": "引擎连接链路",
      "path.accountsCap": "Telegram 账号",
      "path.morningAuto": "账号运行后自动连接",
      "overviewStorage.cardTitle": "本地存储",
      "overviewStorage.loading": "正在统计本地存储…",
      "overviewStorage.manageBtn": "管理存储",
      "overviewAccounts.cardTitle": "账号",
      "overviewAccounts.manageBtn": "管理账号",
      "overviewProxy.configureBtn": "配置代理",
      "action.start": "启动",
      "action.restart": "重启",
      "action.stop": "停止",
      "kv.phase": "运行阶段",
      "kv.desired": "期望状态",
      "kv.restarts": "重启次数",
      "kv.started": "启动时间",
      "kv.control": "控制通道",
      "kv.morning": "morning 连接",
      "kv.datadir": "数据目录",
      "accounts.sectionTitle": "Telegram 账号",
      "accounts.subtitle": "管理接入 morning 的个人号与 Bot 账号",
      "accounts.addBtn": "添加账号",
      "wizard.ariaLabel": "添加 Telegram 账号",
      "wizard.tablistAria": "添加方式",
      "wizard.closeAria": "关闭添加向导",
      "wizard.tabBot": "Bot",
      "wizard.tabQR": "个人号扫码",
      "wizard.tabPhone": "个人号手机号",
      "wizard.botDesc": "输入从 @BotFather 获取的 Bot Token。Token 仅通过脱敏标准输入传递，不会写入日志或命令参数。",
      "wizard.botTokenLabel": "Bot Token",
      "wizard.labelOptional": "备注名称（可选）",
      "wizard.botLabelPlaceholder": "例如：运维通知 Bot",
      "wizard.personalLabelPlaceholder": "个人号备注",
      "wizard.verifyToken": "验证 Token",
      "wizard.confirmAddBot": "确认添加 Bot",
      "wizard.qrDesc": "使用手机端 Telegram 扫描本地离线生成的二维码，全程不请求任何外部二维码接口。",
      "wizard.generateQR": "生成登录二维码",
      "wizard.qrAria": "Telegram 登录二维码",
      "wizard.qrWaiting": "等待手机扫码确认…",
      "wizard.qrAutoRefresh": "二维码过期后将自动刷新",
      "wizard.qrStep1": "打开手机 Telegram",
      "wizard.qrStep2": "设置 › 设备 › 关联桌面设备",
      "wizard.qrStep3": "扫描上方二维码",
      "wizard.qrRefresh": "立即刷新",
      "wizard.cancelLogin": "取消登录",
      "wizard.phoneDesc": "使用国际格式手机号（如 +12025550100）登录个人号。若触发邮箱绑定或短信付费限制，可直接切换扫码登录。",
      "wizard.phoneLabel": "手机号",
      "wizard.sendCode": "发送验证码",
      "wizard.phoneDisplayPrefix": "手机号",
      "wizard.changePhone": "更换手机号",
      "wizard.codePlaceholder": "输入登录验证码",
      "wizard.submitCode": "提交验证码",
      "wizard.resend": "重新发送",
      "wizard.switchToQR": "改用扫码登录",
      "wizard.twofaTitle": "需要两步验证（2FA）密码",
      "wizard.twofaPlaceholder": "输入 Telegram 两步验证密码",
      "wizard.verifySignIn": "验证并登录",
      "proxy.sectionTitle": "网络代理",
      "proxy.desc": "所有 Telegram 账号共享此处代理配置。已保存的密码与密钥不会回显；点击「测试连通」将展示当次测试结果与延迟。",
      "proxy.modeLabel": "代理模式",
      "proxy.optSystem": "跟随系统代理（默认）",
      "proxy.optDirect": "强制直连（direct）",
      "proxy.optSocks5": "SOCKS5",
      "proxy.optHttp": "HTTP / CONNECT",
      "proxy.optMtproxy": "MTProxy（仅个人号 MTProto）",
      "proxy.mtproxyNote": "MTProxy 仅支持个人号（MTProto），Bot HTTPS 账号使用 MTProxy 将报错。",
      "proxy.hostLabel": "主机地址",
      "proxy.portLabel": "端口",
      "proxy.usernameLabel": "用户名（可选）",
      "proxy.usernamePlaceholder": "留空表示无需认证",
      "proxy.passwordLabel": "密码（可选）",
      "proxy.secretLabel": "MTProxy Secret",
      "proxy.saveBtn": "保存设置",
      "proxy.testBtn": "测试连通",
      "storage.sectionTitle": "存储与清理",
      "storage.summaryDesc": "统计本机各账号数据库与媒体缓存占用，按需清理缓存文件。",
      "storage.cleanSectionTitle": "缓存清理",
      "storage.total": "总占用",
      "storage.db": "数据库",
      "storage.media": "媒体缓存",
      "storage.cleanTarget": "清理目标",
      "storage.targetMedia": "媒体缓存（保留元数据）",
      "storage.targetTemp": "临时文件",
      "storage.cleanAccount": "作用账号",
      "storage.allAccounts": "全部账号",
      "storage.olderThanDays": "早于天数（可选）",
      "storage.daysPlaceholder": "0 表示全部",
      "storage.cleanBtn": "执行清理",
    },
  };

  const PHASE_TONES = {
    running: "success",
    starting: "warning",
    restarting: "warning",
    stopped: "neutral",
    failed: "danger",
  };

  const CONN_TONES = {
    connected: "success",
    connecting: "warning",
    reconnecting: "warning",
    flood_wait: "warning",
    auth_expired: "danger",
    frozen: "danger",
    webhook_conflict: "danger",
    proxy_error: "danger",
    stopped: "neutral",
  };

  const CONN_PULSE_ORDER = [
    "connected",
    "connecting",
    "reconnecting",
    "flood_wait",
    "auth_expired",
    "frozen",
    "webhook_conflict",
    "proxy_error",
    "stopped",
  ];

  const ENGINE_LABELS = {
    bot_api: "Bot HTTPS",
    mtproto_user: "MTProto",
    mtproto_bot: "MTProto Bot",
  };

  const ACCOUNT_ACTION_LABELS = {
    en: {
      start: "Start",
      stop: "Stop",
      reconnect: "Reconnect",
      reset: "Reset Cache",
      logout: "Log Out",
      remove: "Remove",
    },
    "zh-Hans": {
      start: "启动",
      stop: "停止",
      reconnect: "重新连接",
      reset: "重置缓存",
      logout: "注销登录",
      remove: "移除",
    },
  };

  const PHASE_LABELS = {
    en: {
      running: "Running",
      starting: "Starting",
      restarting: "Restarting",
      stopped: "Stopped",
      failed: "Failed",
      unmanaged: "Unmanaged",
    },
    "zh-Hans": {
      running: "运行中",
      starting: "启动中",
      restarting: "重启中",
      stopped: "已停止",
      failed: "已熔断",
      unmanaged: "未托管",
    },
  };

  const ENGINE_FOOT_LABELS = {
    en: {
      running: "Engine Running",
      starting: "Engine Starting",
      restarting: "Engine Restarting",
      stopped: "Engine Stopped",
      failed: "Engine Error",
      unmanaged: "Engine Stopped",
    },
    "zh-Hans": {
      running: "引擎运行中",
      starting: "引擎启动中",
      restarting: "引擎重启中",
      stopped: "引擎已停止",
      failed: "引擎异常",
      unmanaged: "引擎已停止",
    },
  };

  const CONN_STATE_LABELS = {
    en: {
      connected: "Online",
      connecting: "Connecting",
      reconnecting: "Reconnecting",
      flood_wait: "Rate Limited",
      auth_expired: "Auth Expired",
      frozen: "Frozen",
      webhook_conflict: "Webhook Conflict",
      proxy_error: "Proxy Error",
      stopped: "Stopped",
      unknown: "Unknown",
    },
    "zh-Hans": {
      connected: "在线",
      connecting: "连接中",
      reconnecting: "重连中",
      flood_wait: "限流冷却",
      auth_expired: "登录失效",
      frozen: "账号受限",
      webhook_conflict: "Webhook 冲突",
      proxy_error: "代理异常",
      stopped: "已停止",
      unknown: "未知",
    },
  };

  const PROXY_MODE_LABELS = {
    en: {
      system: "System",
      direct: "Direct",
      socks5: "SOCKS5",
      http: "HTTP",
      mtproxy: "MTProxy",
    },
    "zh-Hans": {
      system: "跟随系统",
      direct: "直连",
      socks5: "SOCKS5",
      http: "HTTP",
      mtproxy: "MTProxy",
    },
  };

  const CODE_CHANNELS = {
    en: [
      { key: "app", label: "Telegram App Message", desc: "System notification in a logged-in client" },
      { key: "sms", label: "SMS", desc: "Text message sent to your phone number" },
      { key: "call", label: "Phone Call", desc: "Automated voice call from Telegram" },
      { key: "email", label: "Email Code", desc: "Login email linked to your account" },
    ],
    "zh-Hans": [
      { key: "app", label: "Telegram App 内消息", desc: "已登录客户端系统通知" },
      { key: "sms", label: "短信 SMS", desc: "发送至手机号的文本短信" },
      { key: "call", label: "语音电话", desc: "Telegram 语音来电播报" },
      { key: "email", label: "邮箱验证码", desc: "账号绑定的登录邮箱" },
    ],
  };

  const CODE_TYPE_HINTS = {
    en: {
      app: "The verification code was sent to your Telegram app (system notification chat). Enter it below.",
      sms: "The verification code was sent via SMS to this phone number. Enter it below.",
      email: "The verification code was sent to the email linked to this account. Enter it below.",
      call: "Telegram is calling this number with the verification code. Answer and enter it below.",
      other: "The verification code has been sent. Check your Telegram notifications and enter it below.",
    },
    "zh-Hans": {
      app: "验证码已发送至你的 Telegram App 内消息（系统通知对话），请查收并输入。",
      sms: "验证码已通过短信 SMS 发送至该手机号，请查收并输入。",
      email: "验证码已发送至账号绑定的邮箱验证码通道，请查收邮件并输入。",
      call: "Telegram 正在通过语音电话播报验证码，请接听并输入。",
      other: "验证码已发送，请查收 Telegram 登录通知并输入。",
    },
  };

  // Canonical error code dictionary (lowercase snake_case codes shared with plugin/functions/*.js & telegram-engine).
  const ERROR_CODE_MESSAGES = {
    en: {
      not_installed: "telegram-engine executable not found.",
      service_unreachable: "Daemon control socket is unreachable.",
      password_invalid: "Incorrect two-factor authentication password. Please try again.",
      code_invalid: "Incorrect verification code. Please check and try again.",
      code_expired: "Verification code expired. Please request a new code.",
      too_many_attempts: "Too many failed attempts. Please start signing in again.",
      too_many_auth_flows: "Too many active login flows. Please cancel an existing flow or wait for it to expire.",
      auth_flow_expired: "Login session expired. Please sign in again.",
      auth_flow_not_found: "Login session not found or expired. Please sign in again.",
      phone_invalid: "Invalid phone number. Please check the country code and digits.",
      phone_banned: "This phone number has been banned by Telegram.",
      resend_not_ready: "Please wait before requesting another verification code.",
      resend_unavailable: "Unable to resend verification code right now. Please try again later.",
      flood_wait: "Too many requests to Telegram. Please wait and try again later.",
      invalid_argument: "Invalid input argument.",
      timeout: "Request timed out. Please try again.",
      command_failed: "telegram-engine command failed.",
      invalid_json: "telegram-engine did not return valid JSON.",
      service_control_failed: "Managed daemon control failed.",
      auth_failed: "Authentication failed.",
      session_expired: "Login session expired. Please sign in again.",
      proxy_error: "Proxy connection failed.",
      email_setup_required: "Telegram requires setting up a login email first. Please use QR login instead.",
      sms_payment_required: "Telegram charges for SMS codes in this region. Please use QR login instead.",
      payment_setup_required: "Telegram requires paid SMS verification in this region. Please use QR login instead.",
      account_not_registered: "This phone number is not registered on Telegram. Register in the mobile app or use QR login.",
      daemon_action_invalid: "Unsupported daemon action.",
      engine_update_action_invalid: "Unsupported engine update action.",
      proxy_url_invalid: "Invalid proxy mode, host, or port.",
      account_id_required: "A valid account ID is required.",
      bot_token_required: "Please enter a valid Bot Token.",
      phone_required: "Please enter an international phone number (e.g. +12025550100).",
      auth_flow_required: "No active login session. Please start signing in again.",
    },
    "zh-Hans": {
      not_installed: "未找到 telegram-engine 可执行文件。",
      service_unreachable: "守护进程控制通道不可达。",
      password_invalid: "两步验证密码错误，请重新输入。",
      code_invalid: "验证码错误，请核对后重试。",
      code_expired: "验证码已过期，请重新发送或重新发起登录。",
      too_many_attempts: "连续错误次数过多，本次登录已终止，请重新发起登录。",
      too_many_auth_flows: "当前进行中的登录会话过多，请取消已有会话或等待过期后重试。",
      auth_flow_expired: "登录会话已过期，请重新发起登录。",
      auth_flow_not_found: "登录会话不存在或已过期，请重新发起登录。",
      phone_invalid: "手机号格式无效，请检查国家区号与号码后重试。",
      phone_banned: "该手机号已被 Telegram 封禁，无法登录。",
      resend_not_ready: "当前暂不可重新发送验证码，请稍后再试。",
      resend_unavailable: "当前无法重新发送验证码，请稍后再试。",
      flood_wait: "请求过于频繁，触发 Telegram 限流，请稍后再试。",
      invalid_argument: "参数无效。",
      timeout: "请求超时，请重试。",
      command_failed: "telegram-engine 命令执行失败。",
      invalid_json: "telegram-engine 命令未返回有效 JSON。",
      service_control_failed: "守护进程操作失败。",
      auth_failed: "认证失败。",
      session_expired: "登录会话已失效，请重新登录。",
      proxy_error: "代理连接失败。",
      email_setup_required: "Telegram 要求先绑定登录邮箱，请直接改用扫码登录。",
      sms_payment_required: "Telegram 对该地区短信验证码收取费用，请改用扫码登录。",
      payment_setup_required: "Telegram 对该地区短信验证码收取费用，请改用扫码登录。",
      account_not_registered: "该手机号尚未注册 Telegram，请先在手机客户端注册或改用扫码登录。",
      daemon_action_invalid: "不支持的守护进程操作。",
      engine_update_action_invalid: "不支持的引擎更新操作。",
      proxy_url_invalid: "代理模式、主机或端口无效。",
      account_id_required: "缺少有效的账号 ID。",
      bot_token_required: "请输入有效的 Bot Token。",
      phone_required: "请输入国际格式手机号（如 +12025550100）。",
      auth_flow_required: "当前没有进行中的登录会话，请重新发起登录。",
    },
  };

  // Codes where the dictionary entry alone is the complete localized message (without duplicating raw English text).
  const SELF_CONTAINED_ERROR_CODES = new Set([
    "not_installed",
    "password_invalid",
    "code_invalid",
    "code_expired",
    "too_many_attempts",
    "too_many_auth_flows",
    "auth_flow_expired",
    "auth_flow_not_found",
    "phone_invalid",
    "phone_banned",
    "resend_not_ready",
    "resend_unavailable",
    "flood_wait",
    "timeout",
    "invalid_json",
    "session_expired",
    "email_setup_required",
    "sms_payment_required",
    "payment_setup_required",
    "account_not_registered",
    "daemon_action_invalid",
    "engine_update_action_invalid",
    "proxy_url_invalid",
    "account_id_required",
    "bot_token_required",
    "phone_required",
    "auth_flow_required",
  ]);

  const PHONE_FALLBACK_CODES = new Set([
    "email_setup_required",
    "sms_payment_required",
    "payment_setup_required",
    "account_not_registered",
  ]);

  const WIZARD_ACTIONS = new Set([
    "bot-verify",
    "bot-add",
    "qr-start",
    "qr-refresh",
    "phone-start",
    "phone-submit-code",
    "phone-resend",
    "submit-2fa",
  ]);

  const isZh = () => currentLocale === "zh-Hans";
  const t = key => STATIC_COPY[currentLocale]?.[key] ?? STATIC_COPY.en[key] ?? key;

  function localizeError(err, fallbackEn, fallbackZh) {
    const code = typeof err?.code === "string" ? err.code.trim() : "";
    const rawMsg = typeof err?.message === "string" ? err.message.trim() : typeof err?.error === "string" ? err.error.trim() : "";
    const dict = ERROR_CODE_MESSAGES[currentLocale] || ERROR_CODE_MESSAGES.en;
    const enDict = ERROR_CODE_MESSAGES.en;
    if (code && dict[code]) {
      if (SELF_CONTAINED_ERROR_CODES.has(code) || !rawMsg || rawMsg === dict[code] || rawMsg === enDict[code]) {
        return dict[code];
      }
      return isZh() ? `${dict[code]}（${rawMsg}）` : `${dict[code]} (${rawMsg})`;
    }
    if (rawMsg) return rawMsg;
    return isZh() ? fallbackZh || "操作失败，请重试。" : fallbackEn || "Operation failed. Please try again.";
  }

  function makeCodedError(code, fallbackMessage) {
    const msg = ERROR_CODE_MESSAGES[currentLocale]?.[code] || fallbackMessage || code;
    return Object.assign(new Error(msg), { code });
  }

  function makeLocalizedError(en, zh, code = "") {
    return Object.assign(new Error(isZh() ? zh : en), {
      ...(code ? { code } : {}),
      en,
      zh,
    });
  }

  function getTabTitle(tab) {
    return t(`tab.${tab}`) || t("tab.overview");
  }

  function getPhaseMeta(phase) {
    const label = PHASE_LABELS[currentLocale]?.[phase] || PHASE_LABELS[currentLocale]?.unmanaged || "Unmanaged";
    const tone = PHASE_TONES[phase] || "neutral";
    return [label, tone];
  }

  function getConnMeta(state) {
    const label = CONN_STATE_LABELS[currentLocale]?.[state] || state || CONN_STATE_LABELS[currentLocale]?.unknown || "Unknown";
    const tone = CONN_TONES[state] || "neutral";
    return [label, tone];
  }

  function getAccountPulseTone(acc) {
    if (!acc || acc.connectionState === "stopped" || acc.enabled === false) return "off";
    return CONN_TONES[acc.connectionState] || "neutral";
  }

  function getProxyModeLabel(mode) {
    return PROXY_MODE_LABELS[currentLocale]?.[mode] || mode;
  }

  function getAccountActionLabel(op) {
    return ACCOUNT_ACTION_LABELS[currentLocale]?.[op] || op;
  }

  function syncDocumentLang() {
    const langTag = currentLocale === "zh-Hans" ? "zh-Hans" : "en";
    if (document.documentElement) {
      document.documentElement.lang = langTag;
      document.documentElement.setAttribute?.("lang", langTag);
    }
  }

  function applyStaticTranslations() {
    syncDocumentLang();
    for (const node of document.querySelectorAll("[data-i18n]")) {
      const key = node.dataset.i18n;
      if (key) setText(node, t(key));
    }
    for (const node of document.querySelectorAll("[data-i18n-placeholder]")) {
      const key = node.dataset.i18nPlaceholder;
      if (key) node.setAttribute("placeholder", t(key));
    }
    for (const node of document.querySelectorAll("[data-i18n-aria-label]")) {
      const key = node.dataset.i18nAriaLabel;
      if (key) node.setAttribute("aria-label", t(key));
    }
    setText(byId("narrow-title"), getTabTitle(activeTab));
    const detailsBtn = byId("btn-daemon-details");
    const detailsPanel = byId("daemon-details-panel");
    if (detailsBtn && detailsPanel) {
      setText(detailsBtn, detailsPanel.hidden ? t("common.details") : t("common.collapse"));
    }
  }

  /* ---------------- Zero-dependency Offline QR SVG Encoder (ISO/IEC 18004, V1..V9, EC Level M) ---------------- */

  const QR_GF_EXP = new Uint8Array(512);
  const QR_GF_LOG = new Uint8Array(256);
  (() => {
    let x = 1;
    for (let i = 0; i < 255; i++) {
      QR_GF_EXP[i] = x;
      QR_GF_LOG[x] = i;
      x <<= 1;
      if (x & 0x100) x ^= 0x11d;
    }
    for (let i = 255; i < 512; i++) QR_GF_EXP[i] = QR_GF_EXP[i - 255];
  })();

  function qrGfMul(a, b) {
    if (a === 0 || b === 0) return 0;
    return QR_GF_EXP[QR_GF_LOG[a] + QR_GF_LOG[b]];
  }

  function qrRsGenerator(degree) {
    let poly = [1];
    for (let i = 0; i < degree; i++) {
      const next = new Array(poly.length + 1).fill(0);
      const factor = QR_GF_EXP[i];
      for (let j = 0; j < poly.length; j++) {
        next[j] ^= poly[j];
        next[j + 1] ^= qrGfMul(poly[j], factor);
      }
      poly = next;
    }
    return poly;
  }

  function qrRsRemainder(data, ecCount) {
    const gen = qrRsGenerator(ecCount);
    const rem = new Uint8Array(ecCount);
    for (let i = 0; i < data.length; i++) {
      const factor = data[i] ^ rem[0];
      rem.copyWithin(0, 1);
      rem[ecCount - 1] = 0;
      if (factor !== 0) {
        for (let j = 0; j < ecCount; j++) {
          rem[j] ^= qrGfMul(gen[j + 1], factor);
        }
      }
    }
    return rem;
  }

  // Versions 1..9, EC Level M: [totalDataBytes, ecPerBlock, [[blockCount, dataBytesPerBlock], ...], alignCenters, versionBits]
  const QR_SPECS_M = [
    null,
    [16, 10, [[1, 16]], [], 0],
    [28, 16, [[1, 28]], [6, 18], 0],
    [44, 26, [[1, 44]], [6, 22], 0],
    [64, 18, [[2, 32]], [6, 26], 0],
    [86, 24, [[2, 43]], [6, 30], 0],
    [108, 16, [[4, 27]], [6, 34], 0],
    [124, 18, [[4, 31]], [6, 22, 38], 0x07c94],
    [154, 22, [[2, 38], [2, 39]], [6, 24, 42], 0x085bc],
    [182, 22, [[3, 36], [2, 37]], [6, 26, 46], 0x09a99],
  ];

  function qrFormatBitsM(mask) {
    const data = mask & 7;
    let rem = data;
    for (let i = 0; i < 10; i++) {
      rem = (rem << 1) ^ ((rem >>> 9) * 0x537);
    }
    return ((data << 10) | rem) ^ 0x5412;
  }

  function qrMaskBit(mask, r, c) {
    switch (mask) {
      case 0: return (r + c) % 2 === 0;
      case 1: return r % 2 === 0;
      case 2: return c % 3 === 0;
      case 3: return (r + c) % 3 === 0;
      case 4: return (Math.floor(r / 2) + Math.floor(c / 3)) % 2 === 0;
      case 5: return ((r * c) % 2) + ((r * c) % 3) === 0;
      case 6: return (((r * c) % 2) + ((r * c) % 3)) % 2 === 0;
      default: return (((r + c) % 2) + ((r * c) % 3)) % 2 === 0;
    }
  }

  function qrPenaltyScore(modules, size) {
    let score = 0;
    for (let r = 0; r < size; r++) {
      let runColor = -1;
      let runLen = 0;
      for (let c = 0; c < size; c++) {
        const v = modules[r * size + c];
        if (v === runColor) {
          runLen++;
          if (runLen === 5) score += 3;
          else if (runLen > 5) score += 1;
        } else {
          runColor = v;
          runLen = 1;
        }
      }
    }
    for (let c = 0; c < size; c++) {
      let runColor = -1;
      let runLen = 0;
      for (let r = 0; r < size; r++) {
        const v = modules[r * size + c];
        if (v === runColor) {
          runLen++;
          if (runLen === 5) score += 3;
          else if (runLen > 5) score += 1;
        } else {
          runColor = v;
          runLen = 1;
        }
      }
    }
    for (let r = 0; r < size - 1; r++) {
      for (let c = 0; c < size - 1; c++) {
        const v = modules[r * size + c];
        if (
          v === modules[r * size + c + 1] &&
          v === modules[(r + 1) * size + c] &&
          v === modules[(r + 1) * size + c + 1]
        ) {
          score += 3;
        }
      }
    }
    return score;
  }

  function encodeQRMatrix(text) {
    const bytes = new TextEncoder().encode(String(text || ""));
    let version = 0;
    for (let v = 1; v < QR_SPECS_M.length; v++) {
      if (bytes.length + 2 <= QR_SPECS_M[v][0]) {
        version = v;
        break;
      }
    }
    if (!version) throw new Error(isZh() ? "二维码内容超出离线编码容量" : "QR payload exceeds offline encoder capacity");

    const [totalDataBytes, ecPerBlock, blockGroups, alignCenters, versionBits] = QR_SPECS_M[version];
    const size = version * 4 + 17;

    const bits = [];
    const pushBits = (val, len) => {
      for (let i = len - 1; i >= 0; i--) bits.push((val >>> i) & 1);
    };
    pushBits(0b0100, 4);
    pushBits(bytes.length, 8);
    for (let i = 0; i < bytes.length; i++) pushBits(bytes[i], 8);
    const maxBits = totalDataBytes * 8;
    const termLen = Math.min(4, maxBits - bits.length);
    for (let i = 0; i < termLen; i++) bits.push(0);
    while (bits.length % 8 !== 0) bits.push(0);

    const dataCodewords = new Uint8Array(totalDataBytes);
    let bytePos = 0;
    for (let i = 0; i < bits.length; i += 8) {
      let b = 0;
      for (let k = 0; k < 8; k++) b = (b << 1) | bits[i + k];
      dataCodewords[bytePos++] = b;
    }
    const padBytes = [0xec, 0x11];
    for (let p = 0; bytePos < totalDataBytes; p++) {
      dataCodewords[bytePos++] = padBytes[p & 1];
    }

    const dataBlocks = [];
    const ecBlocks = [];
    let offset = 0;
    let maxDataLen = 0;
    for (const [count, dataLen] of blockGroups) {
      if (dataLen > maxDataLen) maxDataLen = dataLen;
      for (let i = 0; i < count; i++) {
        const block = dataCodewords.subarray(offset, offset + dataLen);
        offset += dataLen;
        dataBlocks.push(block);
        ecBlocks.push(qrRsRemainder(block, ecPerBlock));
      }
    }

    const codewords = [];
    for (let i = 0; i < maxDataLen; i++) {
      for (const blk of dataBlocks) {
        if (i < blk.length) codewords.push(blk[i]);
      }
    }
    for (let i = 0; i < ecPerBlock; i++) {
      for (const blk of ecBlocks) codewords.push(blk[i]);
    }

    const base = new Uint8Array(size * size);
    const isFunc = new Uint8Array(size * size);
    const setFunc = (r, c, dark) => {
      if (r < 0 || c < 0 || r >= size || c >= size) return;
      base[r * size + c] = dark ? 1 : 0;
      isFunc[r * size + c] = 1;
    };

    const drawFinder = (top, left) => {
      for (let dr = -1; dr <= 7; dr++) {
        for (let dc = -1; dc <= 7; dc++) {
          const r = top + dr;
          const c = left + dc;
          if (r < 0 || c < 0 || r >= size || c >= size) continue;
          const dist = Math.max(Math.abs(dr - 3), Math.abs(dc - 3));
          setFunc(r, c, dist !== 2 && dist !== 4);
        }
      }
    };
    drawFinder(0, 0);
    drawFinder(0, size - 7);
    drawFinder(size - 7, 0);

    for (let i = 8; i < size - 8; i++) {
      setFunc(6, i, i % 2 === 0);
      setFunc(i, 6, i % 2 === 0);
    }

    for (let i = 0; i < alignCenters.length; i++) {
      for (let j = 0; j < alignCenters.length; j++) {
        const cr = alignCenters[i];
        const cc = alignCenters[j];
        if (
          (cr <= 8 && cc <= 8) ||
          (cr <= 8 && cc >= size - 9) ||
          (cr >= size - 9 && cc <= 8)
        ) {
          continue;
        }
        for (let dr = -2; dr <= 2; dr++) {
          for (let dc = -2; dc <= 2; dc++) {
            const dist = Math.max(Math.abs(dr), Math.abs(dc));
            setFunc(cr + dr, cc + dc, dist !== 1);
          }
        }
      }
    }

    for (let i = 0; i <= 8; i++) {
      if (i !== 6) {
        setFunc(8, i, false);
        setFunc(i, 8, false);
      }
    }
    for (let i = size - 8; i < size; i++) {
      setFunc(8, i, false);
      setFunc(i, 8, false);
    }
    setFunc(size - 8, 8, true);

    if (version >= 7) {
      for (let i = 0; i < 18; i++) {
        const dark = ((versionBits >>> i) & 1) === 1;
        const a = size - 11 + (i % 3);
        const b = Math.floor(i / 3);
        setFunc(a, b, dark);
        setFunc(b, a, dark);
      }
    }

    let bitIdx = 0;
    const totalBits = codewords.length * 8;
    for (let right = size - 1; right >= 1; right -= 2) {
      if (right === 6) right = 5;
      const upward = ((right + 1) & 2) === 0;
      for (let vert = 0; vert < size; vert++) {
        const r = upward ? size - 1 - vert : vert;
        for (let dx = 0; dx < 2; dx++) {
          const c = right - dx;
          if (isFunc[r * size + c]) continue;
          let dark = 0;
          if (bitIdx < totalBits) {
            dark = (codewords[bitIdx >>> 3] >>> (7 - (bitIdx & 7))) & 1;
            bitIdx++;
          }
          base[r * size + c] = dark;
        }
      }
    }

    const writeFormat = (grid, mask) => {
      const fbits = qrFormatBitsM(mask);
      for (let i = 0; i <= 5; i++) grid[i * size + 8] = (fbits >>> i) & 1;
      grid[7 * size + 8] = (fbits >>> 6) & 1;
      grid[8 * size + 8] = (fbits >>> 7) & 1;
      grid[8 * size + 7] = (fbits >>> 8) & 1;
      for (let i = 9; i < 15; i++) grid[8 * size + (14 - i)] = (fbits >>> i) & 1;
      for (let i = 0; i < 8; i++) grid[8 * size + (size - 1 - i)] = (fbits >>> i) & 1;
      for (let i = 8; i < 15; i++) grid[(size - 15 + i) * size + 8] = (fbits >>> i) & 1;
      grid[(size - 8) * size + 8] = 1;
    };

    let bestMask = 0;
    let bestScore = Infinity;
    let bestGrid = null;
    for (let mask = 0; mask < 8; mask++) {
      const grid = base.slice();
      for (let r = 0; r < size; r++) {
        for (let c = 0; c < size; c++) {
          if (!isFunc[r * size + c] && qrMaskBit(mask, r, c)) {
            grid[r * size + c] ^= 1;
          }
        }
      }
      writeFormat(grid, mask);
      const score = qrPenaltyScore(grid, size);
      if (score < bestScore) {
        bestScore = score;
        bestMask = mask;
        bestGrid = grid;
      }
    }
    return { size, modules: bestGrid, mask: bestMask, version };
  }

  function buildQRSvgElement(uri) {
    const { size, modules } = encodeQRMatrix(uri);
    const border = 4;
    const total = size + border * 2;
    const parts = [];
    for (let r = 0; r < size; r++) {
      for (let c = 0; c < size; c++) {
        if (modules[r * size + c]) {
          parts.push(`M${c + border},${r + border}h1v1h-1z`);
        }
      }
    }
    const svg = document.createElementNS(SVG_NS, "svg");
    svg.setAttribute("viewBox", `0 0 ${total} ${total}`);
    svg.setAttribute("shape-rendering", "crispEdges");
    svg.setAttribute("role", "img");
    svg.setAttribute("aria-label", t("wizard.qrAria"));
    const bg = document.createElementNS(SVG_NS, "rect");
    bg.setAttribute("width", String(total));
    bg.setAttribute("height", String(total));
    bg.setAttribute("fill", "#ffffff");
    const path = document.createElementNS(SVG_NS, "path");
    path.setAttribute("d", parts.join(""));
    path.setAttribute("fill", "#111111");
    svg.append(bg, path);
    return svg;
  }

  /* ---------------- UI State ---------------- */

  let status = null;
  let bootError = null;
  let activeTab = "overview";
  let wizardOpen = false;
  let wizardTab = "bot";
  let busy = false;
  let reading = false;
  let pendingRefresh = false;
  let isDocked = true;
  let lastHeaderSignature = null;
  let noticeTimer = null;
  let noticeState = null;
  let pollTimer = null;
  let pollIntervalMs = 0;

  let hostVisible = window.morning?.visibility !== "hidden";
  let effectiveVisible = !document.hidden && hostVisible;

  let authFlow = null; // { mode: "qr"|"phone", epoch?, step?, failed?, authSessionID, qrURI, expiresAt, codeType, passwordHint, qrStartPayload? }
  let qrFlowEpoch = 0;
  let qrPollTimer = null;
  let qrCountdownTimer = null;
  let qrRefreshing = false;
  let qrPolling = false;
  let phoneResendTimer = null;
  let phoneResendUntil = 0;
  let botVerifySeq = 0;
  let proxyTestSeq = 0;

  let lastKnownAccounts = [];
  let selectedCleanAccount = "";
  let cleanAccountUnconfirmed = false;
  let proxySaved = null;
  let proxyFormDirty = false;
  let storageData = null;
  let storageLoading = false;
  let storageFetched = false;
  let storageFailed = false;
  let storageReqSeq = 0;
  let installPreview = { loading: false, fetched: false, version: "", platform: "", unsupportedMessage: "" };
  let engineUpdateInfo = null;
  let pendingAccountConfirm = null;
  const panelErrors = new Map();
  let phoneFallbackError = null;
  let botVerifyResult = null;
  let proxyTestState = null;

  /* ---------------- Helpers ---------------- */

  function el(tag, attrs = {}, ...children) {
    const node = document.createElement(tag);
    for (const [key, val] of Object.entries(attrs)) {
      if (val === undefined || val === null || val === false) continue;
      if (key === "class") node.className = val;
      else if (key === "text") node.textContent = val;
      else node.setAttribute(key, val === true ? "" : String(val));
    }
    for (const child of children) {
      if (child != null && child !== false) node.append(child);
    }
    return node;
  }

  function makeUiSvg(name, size = 14, cls = "") {
    const svg = document.createElementNS(SVG_NS, "svg");
    svg.setAttribute("viewBox", "0 0 24 24");
    svg.setAttribute("width", String(size));
    svg.setAttribute("height", String(size));
    svg.setAttribute("fill", "none");
    svg.setAttribute("stroke", "currentColor");
    svg.setAttribute("stroke-width", "2");
    svg.setAttribute("stroke-linecap", "round");
    svg.setAttribute("stroke-linejoin", "round");
    svg.setAttribute("aria-hidden", "true");
    if (cls) svg.setAttribute("class", cls);
    for (const item of ICON_SVG_DEFS[name] || []) {
      if (typeof item === "string") {
        const p = document.createElementNS(SVG_NS, "path");
        p.setAttribute("d", item);
        svg.append(p);
      } else {
        const node = document.createElementNS(SVG_NS, item.tag);
        for (const [k, v] of Object.entries(item)) {
          if (k !== "tag") node.setAttribute(k, String(v));
        }
        svg.append(node);
      }
    }
    return svg;
  }

  const setText = (node, text) => {
    if (node && node.textContent !== text) node.textContent = text;
  };

  function showView(activeId) {
    for (const id of VIEW_IDS) {
      const node = byId(id);
      if (node) node.hidden = id !== activeId;
    }
  }

  function normalizeVer(raw) {
    if (typeof raw !== "string") return "";
    return raw.trim().replace(/^v/i, "");
  }

  function formatVer(raw) {
    const v = normalizeVer(raw);
    if (!v) return "—";
    if (v.startsWith("(")) return v;
    if (/^[0-9a-f]{7,40}$/i.test(v)) return v;
    return `v${v}`;
  }

  function isDevEngineVersion(raw) {
    const v = normalizeVer(raw);
    return /^0\.0\.0-dev(?:[.+_-].*)?$/i.test(v);
  }

  function formatBytes(bytes) {
    const n = Number(bytes);
    if (!Number.isFinite(n) || n <= 0) return "0 B";
    const units = ["B", "KB", "MB", "GB", "TB"];
    let val = n;
    let idx = 0;
    while (val >= 1024 && idx < units.length - 1) {
      val /= 1024;
      idx++;
    }
    return idx === 0 ? `${Math.round(val)} B` : `${val.toFixed(val >= 100 ? 0 : 1)} ${units[idx]}`;
  }

  function formatTimestamp(iso) {
    if (!iso) return "—";
    const ms = Date.parse(iso);
    if (Number.isNaN(ms)) return iso;
    const d = new Date(ms);
    const pad = n => String(n).padStart(2, "0");
    return `${d.getFullYear()}-${pad(d.getMonth() + 1)}-${pad(d.getDate())} ${pad(d.getHours())}:${pad(d.getMinutes())}:${pad(d.getSeconds())}`;
  }

  function formatUptime(startedAt) {
    if (!startedAt) return "";
    const startMs = Date.parse(startedAt);
    if (Number.isNaN(startMs)) return "";
    const diffSec = Math.max(0, Math.floor((Date.now() - startMs) / 1000));
    const totalMin = Math.floor(diffSec / 60);
    const prefix = isZh() ? "已运行 " : "Up ";
    if (totalMin < 1) return `${prefix}<1m`;
    const days = Math.floor(totalMin / 1440);
    const hours = Math.floor((totalMin % 1440) / 60);
    const mins = totalMin % 60;
    if (days > 0) return `${prefix}${days}d ${hours}h`;
    if (hours > 0) return mins > 0 ? `${prefix}${hours}h ${mins}m` : `${prefix}${hours}h`;
    return `${prefix}${mins}m`;
  }

  function maskPhoneNumber(raw) {
    const clean = String(raw || "").trim().replace(/\s+/g, "");
    if (!clean) return "";
    if (clean.length <= 6) return `${clean.slice(0, 2)}••••`;
    const prefixLen = clean.startsWith("+") ? Math.min(6, clean.length - 4) : Math.min(3, clean.length - 4);
    return `${clean.slice(0, prefixLen)}••••${clean.slice(-4)}`;
  }

  function getKnownAccounts() {
    return status?.ok !== false && Array.isArray(status?.accounts) ? status.accounts : lastKnownAccounts;
  }

  function resolveAccountLabel(id) {
    const acc = getKnownAccounts().find(a => a.id === id);
    return acc?.displayName || id;
  }

  function clearNotice() {
    clearTimeout(noticeTimer);
    noticeTimer = null;
    noticeState = null;
    for (const id of ["notice", "onboarding-notice"]) {
      const node = byId(id);
      if (!node) continue;
      node.hidden = true;
      node.textContent = "";
      node.dataset.tone = "neutral";
    }
  }

  function parseOptionalPositiveInt(raw) {
    const s = String(raw || "").trim();
    if (!s) return undefined;
    if (!/^\d+$/.test(s)) return NaN;
    const n = Number.parseInt(s, 10);
    return Number.isSafeInteger(n) && n > 0 ? n : NaN;
  }

  function notify(textOrRender, tone = "neutral") {
    const targetId = status?.installed ? "notice" : "onboarding-notice";
    const target = byId(targetId);
    if (!target) return;
    const render = typeof textOrRender === "function" ? textOrRender : null;
    target.textContent = render ? render() : String(textOrRender || "");
    target.dataset.tone = tone;
    target.hidden = false;
    noticeState = { targetId, tone, render };
    clearTimeout(noticeTimer);
    noticeTimer = setTimeout(() => {
      target.hidden = true;
      noticeState = null;
    }, 6000);
  }

  function rerenderNotice() {
    if (!noticeState) return;
    const target = byId(noticeState.targetId);
    if (!target || target.hidden) {
      noticeState = null;
      return;
    }
    if (noticeState.render) {
      target.textContent = noticeState.render();
      return;
    }
    clearNotice();
  }

  async function call(name, input = {}) {
    const result = await window.morning.call(name, input);
    if (result?.ok === false) {
      const { error, code, detail, hint, exitCode } = result;
      throw Object.assign(new Error(error || "Operation failed"), { code, detail, hint, exitCode });
    }
    return result;
  }

  async function copyText(text, successMsg) {
    const msg = successMsg || (isZh() ? "已复制到剪贴板。" : "Copied to clipboard.");
    if (!text) return;
    try {
      if (typeof window.morning?.ui?.copyText === "function") {
        await window.morning.ui.copyText(text);
        notify(msg, "success");
        return;
      }
      if (navigator.clipboard?.writeText) {
        await navigator.clipboard.writeText(text);
        notify(msg, "success");
        return;
      }
    } catch {}
    const box = byId("manual-copy");
    const area = byId("selected-text");
    if (box && area) {
      area.value = text;
      box.hidden = false;
      area.focus();
      area.select();
    }
  }

  function clearWizardSecretInputs() {
    for (const id of [
      "bot-token-input",
      "phone-code-input",
      "twofa-password-input",
    ]) {
      const input = byId(id);
      if (input) input.value = "";
    }
  }

  function clearProxySecretInputs() {
    for (const id of ["proxy-password", "proxy-secret"]) {
      const input = byId(id);
      if (input) input.value = "";
    }
  }

  function clearProxyTestResult() {
    proxyTestState = null;
    const box = byId("proxy-test-result");
    if (!box) return;
    box.hidden = true;
    box.dataset.tone = "neutral";
    box.textContent = "";
  }

  function renderProxyTestResult() {
    const box = byId("proxy-test-result");
    if (!box) return;
    if (!proxyTestState) {
      box.hidden = true;
      box.dataset.tone = "neutral";
      box.textContent = "";
      return;
    }
    if (proxyTestState.status === "testing") {
      box.dataset.tone = "neutral";
      setText(box, isZh() ? "正在测试代理连通性…" : "Testing proxy connectivity…");
      box.hidden = false;
      return;
    }
    if (proxyTestState.status === "done") {
      const res = proxyTestState.result || {};
      if (res.reachable) {
        box.dataset.tone = "success";
        const latency = typeof res.latencyMs === "number"
          ? (isZh() ? ` · 延迟 ${res.latencyMs} ms` : ` · ${res.latencyMs} ms`)
          : "";
        setText(box, (isZh() ? "连通测试通过" : "Connection test passed") + latency);
      } else {
        box.dataset.tone = "danger";
        const reason = localizeError(res, "Unable to connect to proxy", "无法连接目标代理");
        setText(box, isZh() ? `连通测试失败：${reason}` : `Connection test failed: ${reason}`);
      }
      box.hidden = false;
      return;
    }
    if (proxyTestState.status === "error") {
      const reason = localizeError(proxyTestState.error, "Proxy test failed", "代理测试命令执行失败");
      box.dataset.tone = "danger";
      setText(box, isZh() ? `连通测试失败：${reason}` : `Connection test failed: ${reason}`);
      box.hidden = false;
    }
  }

  function invalidateProxyTest() {
    proxyTestSeq++;
    clearProxyTestResult();
  }

  function clearBotVerifyResult() {
    botVerifyResult = null;
    const box = byId("bot-verify-result");
    if (!box) return;
    box.hidden = true;
    box.replaceChildren();
  }

  function renderBotVerifyResult() {
    const box = byId("bot-verify-result");
    if (!box) return;
    if (!botVerifyResult) {
      box.hidden = true;
      box.replaceChildren();
      return;
    }
    const bot = botVerifyResult.bot || {};
    const privacyEnabled = !bot.canReadAllGroupMessages;
    const canJoinLabel = bot.canJoinGroups ? (isZh() ? "是" : "Yes") : (isZh() ? "否" : "No");
    const idLine = [bot.username ? `@${bot.username}` : "", `ID ${bot.id ?? "—"}`].filter(Boolean).join(" · ");
    const nodes = [
      el(
        "div",
        { class: "mk-row" },
        el("span", { class: "ico", "aria-hidden": "true" }, makeUiSvg("bot", 16)),
        el(
          "div",
          { class: "grow" },
          el(
            "div",
            { class: "title" },
            el("strong", { text: bot.firstName || "Bot" }),
            el("span", { class: "mk-badge", "data-tone": "success", text: isZh() ? "Token 有效" : "Valid Token" }),
          ),
          el("p", { class: "list-item-meta", text: idLine }),
        ),
      ),
      el(
        "dl",
        { class: "mk-kv" },
        el("dt", { text: isZh() ? "可加入群组" : "Can Join Groups" }),
        el("dd", { text: canJoinLabel }),
        el("dt", { text: "Privacy Mode" }),
        el(
          "dd",
          { class: "title" },
          el("span", { class: "mk-dot", "data-tone": privacyEnabled ? "warning" : "success", "aria-hidden": "true" }),
          el("span", {
            text: privacyEnabled
              ? (isZh() ? "开启" : "Enabled")
              : (isZh() ? "关闭（可读取群内全部消息）" : "Disabled (can read all group messages)"),
          }),
        ),
      ),
    ];
    if (privacyEnabled) {
      nodes.push(
        el("div", {
          class: "mk-callout",
          "data-tone": "warning",
          text: isZh()
            ? "Privacy Mode 已开启：群内仅接收 /命令、@提及与回复。如需读取群内全部消息，请在 @BotFather 使用 /setprivacy 关闭后重新入群。"
            : "Privacy Mode is enabled: in groups this Bot only receives /commands, @mentions, and replies. To read all group messages, disable it in @BotFather via /setprivacy and re-add the Bot.",
        }),
      );
    }
    box.replaceChildren(...nodes);
    box.hidden = false;
  }

  function normalizePanelError(input) {
    if (!input) return null;
    if (typeof input === "string") {
      return { message: input };
    }
    const src = input.err || input;
    return {
      key: typeof input.key === "string" ? input.key : "",
      params: input.params,
      code: typeof src?.code === "string" ? src.code.trim() : "",
      message: typeof src?.message === "string" ? src.message.trim() : typeof src?.error === "string" ? src.error.trim() : "",
      en: typeof input.en === "string" ? input.en : typeof src?.en === "string" ? src.en : "",
      zh: typeof input.zh === "string" ? input.zh : typeof src?.zh === "string" ? src.zh : "",
      fallbackEn: typeof input.fallbackEn === "string" ? input.fallbackEn : "",
      fallbackZh: typeof input.fallbackZh === "string" ? input.fallbackZh : "",
      prefixEn: typeof input.prefixEn === "string" ? input.prefixEn : "",
      prefixZh: typeof input.prefixZh === "string" ? input.prefixZh : "",
    };
  }

  function formatPanelErrorModel(model) {
    if (!model) return "";
    if (model.key) return t(model.key);
    if (model.en || model.zh) return isZh() ? (model.zh || model.en) : (model.en || model.zh);
    const base = localizeError(model, model.fallbackEn, model.fallbackZh);
    if (model.prefixEn || model.prefixZh) {
      return (isZh() ? model.prefixZh : model.prefixEn) + base;
    }
    return base;
  }

  function renderPanelError(id) {
    const box = byId(id);
    if (!box) return;
    const model = panelErrors.get(id);
    const text = model ? formatPanelErrorModel(model) : "";
    if (!text) {
      box.hidden = true;
      box.textContent = "";
    } else {
      box.textContent = text;
      box.hidden = false;
    }
    if (id === "storage-error") {
      const wrap = byId("storage-error-wrap");
      if (wrap) wrap.hidden = box.hidden;
    }
  }

  function renderPhoneFallback() {
    const fb = byId("phone-fallback-qr");
    if (!fb) return;
    if (!phoneFallbackError) {
      fb.hidden = true;
      return;
    }
    setText(byId("phone-fallback-text"), localizeError(phoneFallbackError));
    fb.hidden = false;
  }

  function renderAllPanelErrors() {
    for (const id of ["wizard-error", "storage-error"]) {
      renderPanelError(id);
    }
    renderPhoneFallback();
  }

  function setPanelError(id, input) {
    const model = normalizePanelError(input);
    if (!model) {
      panelErrors.delete(id);
    } else {
      panelErrors.set(id, model);
    }
    renderPanelError(id);
  }

  function setWizardError(input) {
    setPanelError("wizard-error", input);
  }

  function stopQRTimers() {
    if (qrPollTimer) {
      clearInterval(qrPollTimer);
      qrPollTimer = null;
    }
    if (qrCountdownTimer) {
      clearInterval(qrCountdownTimer);
      qrCountdownTimer = null;
    }
  }

  function stopPhoneResendTimer() {
    if (phoneResendTimer) {
      clearInterval(phoneResendTimer);
      phoneResendTimer = null;
    }
    phoneResendUntil = 0;
    syncPhoneResendButton();
  }

  function stopAuthTimers() {
    stopQRTimers();
    stopPhoneResendTimer();
    qrRefreshing = false;
    qrPolling = false;
  }

  function resetAuthFlowState() {
    qrFlowEpoch++;
    stopAuthTimers();
    if (authFlow?.qrStartPayload) {
      authFlow.qrStartPayload.apiHash = undefined;
    }
    authFlow = null;
    clearWizardSecretInputs();
    byId("qr-start-form").hidden = false;
    byId("qr-active-box").hidden = true;
    byId("qr-svg-wrap").replaceChildren();
    byId("phone-step-start").hidden = false;
    byId("phone-step-code").hidden = true;
    phoneFallbackError = null;
    byId("phone-fallback-qr").hidden = true;
    byId("wizard-2fa").hidden = true;
    setWizardError("");
  }

  /* ---------------- Host Header & Responsive Layout ---------------- */

  function syncHostHeader() {
    const setHeader = window.morning?.ui?.setHeader;
    if (typeof setHeader !== "function") return;
    const spec = status?.installed ? { title: getTabTitle(activeTab) } : {};
    const sig = JSON.stringify(spec);
    if (sig === lastHeaderSignature) return;
    lastHeaderSignature = sig;
    try {
      setHeader(spec)?.catch?.(() => {});
    } catch {}
  }

  function measureDocked() {
    const pane = byId("workspace-view");
    const width = pane && !pane.hidden && typeof pane.getBoundingClientRect === "function" ? pane.getBoundingClientRect().width : 0;
    if (width > 0) return width >= DOCK_BREAKPOINT;
    if (typeof window.matchMedia === "function") {
      try {
        return window.matchMedia(`(min-width: ${DOCK_BREAKPOINT}px)`).matches;
      } catch {}
    }
    return (window.innerWidth || DOCK_BREAKPOINT) >= DOCK_BREAKPOINT;
  }

  function setSplitSidebarOpen(open) {
    const pane = byId("workspace-view");
    if (!pane) return;
    const next = Boolean(open);
    if (typeof pane.setSidebarOpen === "function") pane.setSidebarOpen(next);
    else pane.setAttribute("sidebar-open", String(next));
  }

  function syncLayoutMode(force) {
    const nextDocked = measureDocked();
    if (!force && nextDocked === isDocked) return;
    isDocked = nextDocked;
    const narrow = byId("narrow-topbar");
    if (narrow) narrow.hidden = isDocked;
    if (isDocked) setSplitSidebarOpen(true);
  }

  function selectTab(tab) {
    if (!TABS.includes(tab)) return;
    activeTab = tab;
    clearNotice();
    const sidebarNav = byId("sidebar-nav");
    if (sidebarNav) {
      for (const btn of sidebarNav.querySelectorAll("button[data-nav]")) {
        if (btn.dataset.nav === tab) btn.setAttribute("aria-current", "page");
        else btn.removeAttribute("aria-current");
      }
    }
    for (const panel of document.querySelectorAll("[data-panel]")) {
      panel.hidden = panel.dataset.panel !== tab;
    }
    setText(byId("narrow-title"), getTabTitle(tab));
    if (!isDocked) setSplitSidebarOpen(false);
    syncHostHeader();
    syncQRTimers();
    if (tab === "proxy" && status?.installed) {
      void loadProxy({ silent: true });
    } else if (tab === "storage" && status?.installed) {
      void loadStorageStats({ silent: true });
    } else if (tab === "overview" && status?.installed && !storageFetched && !storageLoading) {
      void loadStorageStats({ silent: true });
    }
  }

  function selectWizardTab(tab) {
    botVerifySeq++;
    if (authFlow) {
      void cancelActiveAuthFlow();
    } else {
      qrFlowEpoch++;
      stopAuthTimers();
    }
    wizardTab = tab;
    setWizardError("");
    clearBotVerifyResult();
    byId("wizard-2fa").hidden = true;
    phoneFallbackError = null;
    byId("phone-fallback-qr").hidden = true;
    if (tab === "phone") {
      byId("phone-step-start").hidden = false;
      byId("phone-step-code").hidden = true;
    }
    for (const btn of document.querySelectorAll("[data-wizard-tab]")) {
      btn.setAttribute("aria-selected", String(btn.dataset.wizardTab === tab));
    }
    for (const pane of document.querySelectorAll("[data-wizard-pane]")) {
      pane.hidden = pane.dataset.wizardPane !== tab;
    }
    syncQRTimers();
  }

  function setWizardOpen(open) {
    wizardOpen = Boolean(open);
    byId("add-account-card").hidden = !wizardOpen;
    byId("btn-toggle-add")?.setAttribute("aria-expanded", String(wizardOpen));
    if (!wizardOpen) {
      botVerifySeq++;
      if (authFlow) void cancelActiveAuthFlow();
      else resetAuthFlowState();
      clearBotVerifyResult();
    } else {
      syncQRTimers();
    }
  }

  /* ---------------- Onboarding Preview ---------------- */

  async function fetchInstallPreview() {
    if (installPreview.loading || installPreview.fetched) return;
    installPreview.loading = true;
    try {
      const res = await call("engine-install", { checkOnly: true });
      installPreview = {
        loading: false,
        fetched: true,
        version: typeof res?.version === "string" ? res.version.trim() : "",
        platform: typeof res?.platform === "string" ? res.platform.trim() : "",
        unsupportedMessage: "",
      };
    } catch (error) {
      installPreview = {
        loading: false,
        fetched: true,
        version: "",
        platform: "",
        unsupportedMessage: error?.code === "unsupported_platform" && error.message ? error.message : "",
      };
    }
    if (status?.installed === false) renderOnboarding();
  }

  function renderOnboarding() {
    if (!installPreview.fetched && !installPreview.loading) {
      void fetchInstallPreview();
    }
    const unsupported = Boolean(installPreview.unsupportedMessage);
    const hasVer = !unsupported && Boolean(installPreview.version);
    const unsupportedBox = byId("install-unsupported");
    if (unsupportedBox) {
      unsupportedBox.hidden = !unsupported;
      if (unsupported) setText(unsupportedBox, installPreview.unsupportedMessage);
    }
    const installBtn = byId("btn-engine-install");
    if (installBtn) installBtn.hidden = unsupported;
    const previewBox = byId("install-preview");
    if (previewBox) {
      previewBox.hidden = !hasVer;
      if (hasVer) {
        const ver = formatVer(installPreview.version);
        setText(
          byId("install-preview-text"),
          installPreview.platform ? `telegram-engine ${ver} · ${installPreview.platform}` : `telegram-engine ${ver}`,
        );
      }
    }
  }

  /* ---------------- Rendering ---------------- */

  function compareCoreSemVer(a, b) {
    const parse = raw => {
      const clean = String(raw || "").trim().replace(/^v/i, "").split(/[-+]/)[0];
      const parts = clean.split(".").map(n => Number.parseInt(n, 10));
      return parts.length === 3 && parts.every(n => Number.isInteger(n) && n >= 0) ? parts : null;
    };
    const pa = parse(a);
    const pb = parse(b);
    if (!pa || !pb) return 0;
    for (let i = 0; i < 3; i++) {
      if (pa[i] !== pb[i]) return pa[i] < pb[i] ? -1 : 1;
    }
    return 0;
  }

  function renderSidebarMeta() {
    const svc = status?.service || null;
    const phase = svc?.phase || "";
    const hasErr = phase === "failed" || Boolean(svc?.failure) || status?.ok === false;
    const [phaseLabel, baseTone] = getPhaseMeta(phase);
    const tone = hasErr ? "danger" : baseTone;
    const footDict = ENGINE_FOOT_LABELS[currentLocale] || ENGINE_FOOT_LABELS.en;
    const footText = hasErr ? footDict.failed : (footDict[phase] || footDict.stopped);

    const footDot = byId("sidebar-engine-dot");
    if (footDot) footDot.dataset.tone = tone;
    setText(byId("sidebar-engine-text"), footText);
    const ver = formatVer(status?.version);
    setText(byId("sidebar-engine-ver"), ver === "—" ? "" : ver);

    const narrowBadge = byId("narrow-engine-badge");
    const narrowDot = byId("narrow-engine-dot");
    if (narrowBadge) narrowBadge.dataset.tone = tone;
    if (narrowDot) narrowDot.dataset.tone = tone;
    setText(byId("narrow-engine-label"), hasErr ? (PHASE_LABELS[currentLocale]?.failed || "Failed") : phaseLabel);

    const accounts = getKnownAccounts();
    const hasDanger = accounts.some(a => getAccountPulseTone(a) === "danger");
    const hasWarn = accounts.some(a => a.connectionState === "flood_wait");
    const acctDot = byId("nav-accounts-dot");
    if (acctDot) {
      const warnTone = hasDanger ? "danger" : hasWarn ? "warning" : "";
      acctDot.hidden = !warnTone;
      if (warnTone) acctDot.dataset.tone = warnTone;
    }
    const acctCount = byId("nav-accounts-count");
    if (acctCount) {
      acctCount.hidden = accounts.length === 0;
      setText(acctCount, String(accounts.length));
    }
  }

  function renderEnginePipeline(running, phase, uptimeText) {
    const accounts = getKnownAccounts();
    const personal = accounts.filter(a => a.accountType !== "bot");
    const bots = accounts.filter(a => a.accountType === "bot");
    const onlineAll = accounts.filter(a => a.connectionState === "connected");
    const hasBroken = accounts.some(a => getAccountPulseTone(a) === "danger");

    const buildGroupRow = (iconName, label, list) => {
      const online = list.filter(a => a.connectionState === "connected").length;
      let rightText;
      if (list.length === 0) {
        rightText = isZh() ? "未添加" : "Not added";
      } else if (!running && online === 0) {
        rightText = isZh() ? `${list.length} 个已停止` : `${list.length} stopped`;
      } else if (online > 0) {
        rightText = online === list.length
          ? (isZh() ? `${online} 在线` : `${online} online`)
          : (isZh() ? `${online}/${list.length} 在线` : `${online}/${list.length} online`);
      } else if (list.some(a => getAccountPulseTone(a) === "danger")) {
        rightText = isZh() ? "连接异常" : "Error";
      } else {
        rightText = isZh() ? `0/${list.length} 在线` : `0/${list.length} online`;
      }
      return el(
        "div",
        { class: "flex-line", style: "font-size: 13px; min-height: 22px" },
        el("span", { class: online > 0 ? "t-pass" : "t-skip" }, makeUiSvg(iconName, 15)),
        el("span", { style: "white-space: nowrap", text: label }),
        el("span", { class: "grow cut note num", style: "text-align: right", text: rightText }),
      );
    };

    const listEl = byId("engine-accounts-list");
    if (listEl) {
      listEl.replaceChildren(
        buildGroupRow("user", isZh() ? "个人号" : "Personal", personal),
        buildGroupRow("bot", isZh() ? "Bot" : "Bots", bots),
      );
    }

    const flowing = running && onlineAll.length > 0;
    const morningConn = running && Boolean(status?.morningConnected);

    const linkA = byId("engine-link-a");
    if (linkA) {
      linkA.dataset.on = flowing ? "1" : "0";
      linkA.setAttribute(
        "aria-label",
        flowing
          ? (isZh() ? "账号正在运行" : "Accounts active")
          : (isZh() ? "没有在线账号" : "No active accounts"),
      );
    }

    const linkB = byId("engine-link-b");
    if (linkB) {
      linkB.dataset.on = morningConn ? "1" : "0";
      linkB.setAttribute(
        "aria-label",
        morningConn
          ? (isZh() ? "已连接 morning" : "Connected to morning")
          : (isZh() ? "未连接 morning" : "Not connected to morning"),
      );
    }

    const [phaseLabel] = getPhaseMeta(phase);
    let loadVal;
    let loadSub;
    if (running) {
      loadVal = isZh()
        ? `${onlineAll.length} 个在线`
        : `${onlineAll.length} active`;
      if (uptimeText) {
        loadSub = uptimeText;
      } else if (onlineAll.length > 0) {
        loadSub = isZh() ? "运行中" : "Running";
      } else if (hasBroken) {
        loadSub = isZh() ? "部分账号异常" : "Account error";
      } else if (accounts.length === 0) {
        loadSub = isZh() ? "等待添加账号" : "Waiting for accounts";
      } else {
        loadSub = isZh() ? "等待账号连接" : "Waiting for accounts";
      }
    } else if (phase === "starting" || phase === "restarting") {
      loadVal = phaseLabel;
      loadSub = isZh() ? "正在启动服务…" : "Starting service…";
    } else {
      loadVal = isZh() ? "未运行" : "Stopped";
      loadSub = isZh() ? "启动后自动接入账号" : "Start to connect accounts";
    }
    setText(byId("engine-node-load"), loadVal);
    setText(byId("engine-node-load-text"), loadSub);

    const morningVal = morningConn
      ? (isZh() ? "已连接" : "Connected")
      : (running && !hasBroken && accounts.length === 0)
        ? (isZh() ? "等待账号" : "Waiting")
        : (isZh() ? "未连接" : "Disconnected");
    const morningSub = morningConn
      ? (onlineAll.length > 0
        ? (isZh() ? `${onlineAll.length} 个账号实时同步中` : `${onlineAll.length} account${onlineAll.length === 1 ? "" : "s"} synced`)
        : (isZh() ? "通道连接已就绪" : "Channel bridge ready"))
      : hasBroken
        ? (isZh() ? "部分账号异常，请检查账号管理" : "Account error, check Accounts")
        : t("path.morningAuto");
    setText(byId("engine-node-morning"), morningVal);
    setText(byId("engine-node-morning-text"), morningSub);
  }

  function renderDaemonSection() {
    const svc = status?.service || null;
    const phase = svc?.phase || "";
    const [phaseLabel, phaseTone] = getPhaseMeta(phase);

    const running = phase === "running";
    const active = running || phase === "starting" || phase === "restarting";

    const emblem = byId("engine-emblem");
    if (emblem) emblem.dataset.on = running && status?.ok !== false ? "1" : "0";

    const badge = byId("daemon-phase-badge");
    const dot = byId("daemon-phase-dot");
    badge.dataset.tone = phaseTone;
    dot.dataset.tone = phaseTone;
    setText(byId("daemon-phase-label"), phaseLabel);

    const startBtn = byId("btn-daemon-start");
    const stopBtn = byId("btn-daemon-stop");
    const restartBtn = byId("btn-daemon-restart");
    startBtn.hidden = active;
    startBtn.disabled = busy || active;
    stopBtn.hidden = !active;
    stopBtn.disabled = busy || !active;
    restartBtn.hidden = !active;
    restartBtn.disabled = busy || !active;

    const uptimeEl = byId("daemon-uptime");
    const uptimeText = active ? formatUptime(svc?.startedAt) : "";
    if (uptimeEl) {
      setText(uptimeEl, uptimeText);
      uptimeEl.hidden = !uptimeText;
    }

    const digestWarn = byId("daemon-digest-warn");
    digestWarn.hidden = svc?.digestMismatch !== true;

    const failureBox = byId("daemon-failure-box");
    if (svc?.failure) {
      setText(
        byId("daemon-failure-text"),
        isZh() ? `最近失败诊断：${svc.failure}` : `Last failure diagnostic: ${svc.failure}`,
      );
      failureBox.hidden = false;
    } else {
      failureBox.hidden = true;
    }

    const unreachableBox = byId("daemon-unreachable-box");
    if (status?.ok === false && (status?.error || status?.code)) {
      const msg = localizeError(status);
      setText(
        byId("daemon-unreachable-text"),
        status.hint ? (isZh() ? `${msg}（${status.hint}）` : `${msg} (${status.hint})`) : msg,
      );
      unreachableBox.hidden = false;
    } else if (phase === "running" && status?.daemonReachable === false) {
      setText(
        byId("daemon-unreachable-text"),
        isZh()
          ? "守护进程已拉起，但 control.sock 暂未就绪，请稍候刷新。"
          : "Daemon is starting, but control.sock is not ready yet. Please refresh shortly.",
      );
      unreachableBox.hidden = false;
    } else {
      unreachableBox.hidden = true;
    }

    const outdated = Boolean(
      status?.version &&
      status?.minEngineVersion &&
      !isDevEngineVersion(status.version) &&
      compareCoreSemVer(status.version, status.minEngineVersion) < 0,
    );
    const minWarn = byId("engine-min-version-warn");
    const minUpdateBtn = byId("btn-engine-min-update");
    if (minUpdateBtn) minUpdateBtn.disabled = busy;
    if (minWarn) {
      minWarn.hidden = !outdated;
      if (outdated) {
        setText(
          byId("engine-min-version-text"),
          isZh()
            ? `当前引擎版本 ${status.version} 低于插件最低要求 ${status.minEngineVersion}，请升级以保证完整兼容。`
            : `Installed engine version ${status.version} is below the plugin minimum ${status.minEngineVersion}. Please update for full compatibility.`,
        );
      }
    }

    const errorWrap = byId("engine-error-wrap");
    if (errorWrap) {
      errorWrap.hidden = Boolean(
        minWarn.hidden && digestWarn.hidden && failureBox.hidden && unreachableBox.hidden,
      );
    }

    renderEnginePipeline(running, phase, uptimeText);

    setText(byId("kv-phase"), phase ? phaseLabel : PHASE_LABELS[currentLocale].unmanaged);
    setText(
      byId("kv-desired"),
      svc?.desiredState === "running"
        ? (isZh() ? "保持运行" : "Running")
        : svc?.desiredState === "stopped"
          ? (isZh() ? "已停止" : "Stopped")
          : "—",
    );
    setText(byId("kv-restarts"), svc ? String(svc.restartCount ?? 0) : "0");
    setText(byId("kv-started"), formatTimestamp(svc?.startedAt));
    setText(
      byId("kv-control"),
      status?.daemonReachable
        ? (isZh() ? "control.sock 可达" : "control.sock reachable")
        : (isZh() ? "未连接" : "Disconnected"),
    );
    setText(
      byId("kv-morning"),
      status?.morningConnected
        ? (isZh() ? "已连接 morning" : "Connected to morning")
        : (isZh() ? "未连接" : "Disconnected"),
    );
    setText(
      byId("kv-datadir"),
      status?.dataDir || (isZh() ? "由宿主 MORNING_PLUGIN_DATA_DIR 注入" : "Injected via host MORNING_PLUGIN_DATA_DIR"),
    );

    // Engine version stat card
    setText(byId("kv-version"), formatVer(status?.version));
    const versionBadge = byId("version-badge");
    const updateStatusEl = byId("engine-update-status");
    const applyBtn = byId("btn-engine-apply");
    const checkBtn = byId("btn-engine-check");
    const recheckBtn = byId("btn-engine-recheck");
    if (checkBtn) checkBtn.disabled = busy;
    if (recheckBtn) recheckBtn.disabled = busy;

    const hasUpdate = Boolean(engineUpdateInfo?.updateAvailable && engineUpdateInfo?.latestVersion);
    if (versionBadge) {
      if (hasUpdate) {
        versionBadge.dataset.tone = "warning";
        setText(versionBadge, isZh() ? "可更新" : "Update available");
        versionBadge.hidden = false;
      } else if (outdated) {
        versionBadge.dataset.tone = "warning";
        setText(versionBadge, isZh() ? "版本过低" : "Outdated");
        versionBadge.hidden = false;
      } else if (engineUpdateInfo && engineUpdateInfo.ok !== false) {
        versionBadge.dataset.tone = "success";
        setText(versionBadge, isZh() ? "最新" : "Latest");
        versionBadge.hidden = false;
      } else {
        versionBadge.hidden = true;
      }
    }

    const showApply = hasUpdate || outdated;
    if (applyBtn) {
      applyBtn.hidden = !showApply;
      applyBtn.disabled = busy;
      if (hasUpdate) {
        setText(
          applyBtn,
          isZh()
            ? `更新至 ${formatVer(engineUpdateInfo.latestVersion)}`
            : `Update to ${formatVer(engineUpdateInfo.latestVersion)}`,
        );
      } else {
        setText(applyBtn, t("engine.updateBtn"));
      }
    }
    if (checkBtn) {
      checkBtn.hidden = showApply;
    }
    if (updateStatusEl) {
      if (hasUpdate) {
        setText(
          updateStatusEl,
          isZh()
            ? `${formatVer(engineUpdateInfo.latestVersion)} 已发布`
            : `${formatVer(engineUpdateInfo.latestVersion)} available`,
        );
      } else if (outdated) {
        setText(
          updateStatusEl,
          isZh()
            ? `最低要求版本 ${formatVer(status.minEngineVersion)}`
            : `Minimum required: ${formatVer(status.minEngineVersion)}`,
        );
      } else if (engineUpdateInfo && engineUpdateInfo.ok !== false) {
        setText(updateStatusEl, isZh() ? "已是最新版本" : "Up to date");
      } else {
        setText(updateStatusEl, t("engine.notChecked"));
      }
    }

    renderSidebarMeta();
  }

  function renderOverviewAccountsCard() {
    const accounts = getKnownAccounts();
    let online = 0;
    let transitional = 0;
    let broken = 0;
    let stopped = 0;
    for (const acc of accounts) {
      const tone = getAccountPulseTone(acc);
      if (tone === "success") online++;
      else if (tone === "warning") transitional++;
      else if (tone === "danger") broken++;
      else stopped++;
    }

    const badge = byId("accounts-summary-badge");
    if (badge) {
      if (accounts.length > 0) {
        badge.dataset.tone = online > 0 ? "success" : "neutral";
        setText(
          badge,
          isZh()
            ? `${accounts.length} 个账号 · ${online} 个在线`
            : `${accounts.length} account${accounts.length === 1 ? "" : "s"} · ${online} online`,
        );
        badge.hidden = false;
      } else {
        badge.hidden = true;
      }
    }

    const summaryEl = byId("overview-accounts-summary");
    let summary;
    if (accounts.length === 0) {
      summary = isZh() ? "还没有账号" : "No accounts yet";
    } else {
      const parts = [
        isZh() ? `共 ${accounts.length} 个账号` : `${accounts.length} account${accounts.length === 1 ? "" : "s"}`,
      ];
      if (online > 0) parts.push(isZh() ? `${online} 个在线` : `${online} online`);
      if (transitional > 0) parts.push(isZh() ? `${transitional} 个重连/限流` : `${transitional} pending`);
      if (broken > 0) parts.push(isZh() ? `${broken} 个异常` : `${broken} error`);
      if (stopped > 0) parts.push(isZh() ? `${stopped} 个已停止` : `${stopped} stopped`);
      summary = parts.join(" · ");
    }
    setText(summaryEl, summary);

    const pulseEl = byId("overview-accounts-pulse");
    if (pulseEl) {
      pulseEl.setAttribute("aria-label", summary);
      const sorted = accounts.slice().sort(
        (a, b) => CONN_PULSE_ORDER.indexOf(a.connectionState || "stopped") - CONN_PULSE_ORDER.indexOf(b.connectionState || "stopped"),
      );
      const pills = sorted.length > 0
        ? sorted.map(a => el("i", { "data-tone": getAccountPulseTone(a) }))
        : [el("i", { "data-tone": "off" })];
      pulseEl.replaceChildren(...pills);
    }

    const rowsEl = byId("overview-accounts-rows");
    if (rowsEl) {
      const groups = [
        { icon: "user", label: isZh() ? "个人号" : "Personal", list: accounts.filter(a => a.accountType !== "bot") },
        { icon: "bot", label: isZh() ? "Bot" : "Bots", list: accounts.filter(a => a.accountType === "bot") },
      ];
      const rows = groups.map(group => {
        const parts = [];
        const gOnline = group.list.filter(a => getAccountPulseTone(a) === "success").length;
        const gWarn = group.list.filter(a => getAccountPulseTone(a) === "warning").length;
        const gDanger = group.list.filter(a => getAccountPulseTone(a) === "danger").length;
        const gOff = group.list.filter(a => getAccountPulseTone(a) === "off").length;
        if (gOnline > 0) parts.push({ tone: "success", text: isZh() ? `${gOnline} 在线` : `${gOnline} online` });
        if (gWarn > 0) parts.push({ tone: "warning", text: isZh() ? `${gWarn} 重连/限流` : `${gWarn} pending` });
        if (gDanger > 0) parts.push({ tone: "danger", text: isZh() ? `${gDanger} 异常` : `${gDanger} error` });
        if (gOff > 0) parts.push({ tone: "off", text: isZh() ? `${gOff} 已停止` : `${gOff} stopped` });
        if (parts.length === 0) {
          parts.push({ tone: "off", text: isZh() ? "尚未添加" : "Not added" });
        }
        return el(
          "div",
          { class: "flex-line line overview-row" },
          el("span", { class: "ico sm" }, makeUiSvg(group.icon, 14)),
          el("span", { class: "name", style: "white-space: nowrap", text: group.label }),
          el("span", { class: "grow" }),
          el(
            "span",
            { class: "flex-line wrap note overview-row-parts" },
            ...parts.map(part =>
              el(
                "span",
                { class: "flex-line overview-row-part" },
                el("span", { class: "mk-dot", "data-tone": part.tone, "aria-hidden": "true" }),
                el("span", { class: "num", text: part.text }),
              ),
            ),
          ),
        );
      });
      rowsEl.replaceChildren(...rows);
    }
  }

  function renderOverviewProxyCard(proxy) {
    const rowsEl = byId("overview-proxy-rows");
    if (!rowsEl) return;
    const mode = proxy?.mode || "system";
    const hasBots = getKnownAccounts().some(a => a.accountType === "bot");
    const modeTone = mode === "mtproxy" && hasBots ? "warning" : mode === "direct" ? "neutral" : "success";

    let endpointText;
    if (mode === "system") {
      if (proxy?.effective && proxy.effective !== "direct") {
        endpointText = proxy.effective;
      } else if (proxy?.effective === "direct") {
        endpointText = isZh() ? "直连（无系统代理）" : "Direct (no system proxy)";
      } else {
        endpointText = isZh() ? "自动检测" : "Auto-detect";
      }
    } else if (mode === "direct") {
      endpointText = isZh() ? "直连 Telegram" : "Direct connection";
    } else {
      endpointText = proxy?.host && proxy?.port ? `${proxy.host}:${proxy.port}` : "—";
    }

    let credText;
    if (proxy?.hasPassword) credText = isZh() ? "已保存密码" : "Password saved";
    else if (proxy?.hasSecret) credText = isZh() ? "已保存 Secret" : "Secret saved";
    else credText = isZh() ? "无" : "None";

    rowsEl.replaceChildren(
      el(
        "div",
        { class: "flex-line line overview-row" },
        el("span", { class: "ico sm" }, makeUiSvg("globe", 14)),
        el("span", { class: "name", style: "white-space: nowrap", text: isZh() ? "代理模式" : "Mode" }),
        el("span", { class: "grow" }),
        el(
          "span",
          { class: "flex-line note overview-row-part" },
          el("span", { class: "mk-dot", "data-tone": modeTone, "aria-hidden": "true" }),
          el("span", { text: getProxyModeLabel(mode) }),
        ),
      ),
      el(
        "div",
        { class: "flex-line line overview-row" },
        el("span", { class: "ico sm" }, makeUiSvg("link", 14)),
        el("span", { class: "name", style: "white-space: nowrap", text: isZh() ? "当前出口" : "Endpoint" }),
        el("span", { class: "grow cut note num", style: "text-align: right", text: endpointText }),
      ),
      el(
        "div",
        { class: "flex-line line overview-row" },
        el("span", { class: "ico sm" }, makeUiSvg("key", 14)),
        el("span", { class: "name", style: "white-space: nowrap", text: isZh() ? "认证凭据" : "Credentials" }),
        el("span", { class: "grow cut note", style: "text-align: right", text: credText }),
      ),
    );
  }

  function renderStorageBar(barEl, dbBytes, mediaBytes) {
    if (!barEl) return;
    const db = Math.max(0, Number(dbBytes) || 0);
    const media = Math.max(0, Number(mediaBytes) || 0);
    const sum = db + media;
    if (sum <= 0) {
      barEl.replaceChildren();
      return;
    }
    const dbPct = db > 0 ? Math.max(2, Math.round((db / sum) * 100)) : 0;
    const mediaPct = media > 0 ? Math.max(2, 100 - dbPct) : 0;
    const parts = [];
    if (db > 0) {
      const node = el("i", { class: "c-db" });
      node.style.width = `${media > 0 ? Math.min(98, dbPct) : 100}%`;
      parts.push(node);
    }
    if (media > 0) {
      const node = el("i", { class: "c-media" });
      node.style.width = `${db > 0 ? Math.min(98, mediaPct) : 100}%`;
      parts.push(node);
    }
    barEl.replaceChildren(...parts);
  }

  function buildAccountCard(acc) {
    const isBot = acc.accountType === "bot";
    const [connLabel, connTone] = getConnMeta(acc.connectionState);
    const quota = Number(acc.mediaQuotaBytes || 0);
    const used = Number(acc.mediaCacheBytes || 0);
    const pct = quota > 0 ? Math.min(100, Math.round((used / quota) * 100)) : 0;
    const quotaTone = pct >= 95 ? "danger" : pct >= 80 ? "warning" : "normal";

    const card = el("article", { class: "mk-card mk-stack" });

    const iconEl = el(
      "span",
      { class: `ico ${isBot ? "" : "primary"}`, "aria-hidden": "true" },
      makeUiSvg(isBot ? "bot" : "user", 16),
    );
    const titleBadges = el(
      "div",
      { class: "title" },
      el("h3", { text: acc.displayName || acc.id }),
      el("span", { class: "mk-badge", "data-tone": "neutral", text: isBot ? "Bot" : (isZh() ? "个人号" : "Personal") }),
      el("span", { class: "mk-badge", "data-tone": "neutral", text: ENGINE_LABELS[acc.engine] || acc.engine || "" }),
      el(
        "span",
        { class: "mk-badge", "data-tone": connTone },
        el("span", { class: "mk-dot", "data-tone": connTone, "aria-hidden": "true" }),
        el("span", { text: connLabel }),
      ),
    );

    const subParts = [acc.id];
    if (acc.username) subParts.push(`@${acc.username}`);
    if (acc.phoneMasked) subParts.push(acc.phoneMasked);
    if (acc.dcID) subParts.push(`DC ${acc.dcID}`);

    const actionNodes = [];
    if (acc.channelID) {
      actionNodes.push(
        el(
          "button",
          {
            type: "button",
            class: "mk-btn",
            "data-variant": "secondary",
            "data-size": "sm",
            "data-action": "open-channel",
            "data-channel-id": acc.channelID,
          },
          el("mk-icon", { name: "external-link", size: "13" }),
          el("span", { text: isZh() ? "打开 Channel" : "Open Channel" }),
        ),
      );
    }
    const isStopped = acc.connectionState === "stopped" || acc.enabled === false;
    actionNodes.push(
      el("button", {
        type: "button",
        class: "mk-btn",
        "data-variant": "secondary",
        "data-size": "sm",
        "data-action": "account-op",
        "data-op": isStopped ? "start" : "stop",
        "data-account-id": acc.id,
        text: getAccountActionLabel(isStopped ? "start" : "stop"),
      }),
    );

    const moreItems = [
      el("button", {
        type: "button",
        class: "more-item",
        role: "menuitem",
        "data-action": "account-op",
        "data-op": "reconnect",
        "data-account-id": acc.id,
        text: getAccountActionLabel("reconnect"),
      }),
    ];
    if (isStopped) {
      moreItems.push(
        el("button", {
          type: "button",
          class: "more-item",
          role: "menuitem",
          "data-action": "account-confirm",
          "data-op": "reset",
          "data-account-id": acc.id,
          text: getAccountActionLabel("reset"),
        }),
      );
    }
    if (!isBot) {
      moreItems.push(
        el("button", {
          type: "button",
          class: "more-item",
          role: "menuitem",
          "data-action": "account-confirm",
          "data-op": "logout",
          "data-account-id": acc.id,
          text: getAccountActionLabel("logout"),
        }),
      );
    }
    moreItems.push(
      el("button", {
        type: "button",
        class: "more-item more-item-danger",
        role: "menuitem",
        "data-action": "account-confirm",
        "data-op": "remove",
        "data-account-id": acc.id,
        text: getAccountActionLabel("remove"),
      }),
    );
    actionNodes.push(
      el(
        "details",
        { class: "more-menu", "data-more-menu": acc.id },
        el(
          "summary",
          { class: "mk-btn more-trigger", "data-variant": "ghost", "data-size": "sm", "aria-label": isZh() ? "更多操作" : "More actions" },
          el("mk-icon", { name: "ellipsis", size: "14" }),
        ),
        el("div", { class: "more-popover", role: "menu" }, ...moreItems),
      ),
    );

    card.append(
      el(
        "div",
        { class: "mk-row" },
        iconEl,
        el("div", { class: "grow" }, titleBadges, el("p", { text: subParts.join(" · ") })),
        el("div", { class: "actions" }, ...actionNodes),
      ),
    );

    let mediaMetricNode;
    if (quota > 0) {
      const quotaFill = el("div", { class: "quota-fill" });
      quotaFill.style.width = `${pct}%`;
      if (quotaTone !== "normal") quotaFill.dataset.tone = quotaTone;
      mediaMetricNode = el(
        "div",
        { class: "quota-wrap" },
        el("span", { text: isZh() ? `媒体缓存 ${formatBytes(used)} / ${formatBytes(quota)}` : `Media Cache ${formatBytes(used)} / ${formatBytes(quota)}` }),
        el("div", { class: "quota-track", "aria-hidden": "true" }, quotaFill),
      );
    } else {
      mediaMetricNode = el("span", { text: isZh() ? `媒体缓存 ${formatBytes(used)}` : `Media Cache ${formatBytes(used)}` });
    }

    card.append(
      el(
        "div",
        { class: "account-metrics" },
        el("span", { text: isZh() ? `会话 ${Number(acc.sessionCount || 0).toLocaleString()}` : `Sessions ${Number(acc.sessionCount || 0).toLocaleString()}` }),
        el("span", { text: isZh() ? `消息 ${Number(acc.messageCount || 0).toLocaleString()}` : `Messages ${Number(acc.messageCount || 0).toLocaleString()}` }),
        acc.dcID ? el("span", { text: isZh() ? `数据中心 DC ${acc.dcID}` : `DC ${acc.dcID}` }) : null,
        mediaMetricNode,
      ),
    );

    const detailParts = [];
    if (acc.stateDetail) detailParts.push(acc.stateDetail);
    if (acc.connectionState === "flood_wait" && acc.floodWaitUntil) {
      detailParts.push(isZh() ? `预计恢复时间：${formatTimestamp(acc.floodWaitUntil)}` : `Resumes at: ${formatTimestamp(acc.floodWaitUntil)}`);
    } else if (acc.connectionState === "webhook_conflict") {
      detailParts.push(
        isZh()
          ? "检测到外部 Webhook 冲突，请清理或停用外部 Webhook 后重连。"
          : "External webhook conflict detected. Clear or disable the external webhook and reconnect.",
      );
    } else if (acc.connectionState === "auth_expired") {
      detailParts.push(
        isZh()
          ? "凭据已失效，本地历史保持只读；请重新验证或重新登录。"
          : "Credentials expired; local history remains read-only. Re-verify or sign in again.",
      );
    } else if (acc.connectionState === "frozen") {
      detailParts.push(
        isZh()
          ? "账号已被 Telegram 限制，已停止自动重试。"
          : "Account is restricted by Telegram; automatic retries are paused.",
      );
    }
    if (detailParts.length > 0) {
      card.append(
        el("div", {
          class: "mk-callout",
          "data-tone": connTone === "danger" ? "danger" : "warning",
          text: detailParts.join(" · "),
        }),
      );
    }

    if (pendingAccountConfirm && pendingAccountConfirm.id === acc.id) {
      const op = pendingAccountConfirm.action;
      const name = acc.displayName || acc.id;
      const msg =
        op === "remove"
          ? (isZh() ? `确认移除账号 ${name}？` : `Remove account ${name}?`)
          : op === "logout"
            ? (isZh() ? `确认向 Telegram 注销当前设备会话 ${name}？` : `Log out this device session for ${name} on Telegram?`)
            : (isZh() ? `确认清空 ${name} 的本地消息与媒体缓存（保留账号绑定）？` : `Clear local messages and media cache for ${name} (keeping account binding)?`);
      const bar = el("div", { class: "confirm-bar" }, el("p", { class: "confirm-bar-msg", text: msg }));
      if (op === "remove") {
        const chk = el("input", { type: "checkbox", class: "mk-checkbox", id: `purge-${acc.id}` });
        bar.append(
          el(
            "label",
            { class: "confirm-label" },
            chk,
            el("span", { text: isZh() ? "同时删除本地数据（--purge）" : "Also delete local data (--purge)" }),
          ),
        );
      }
      bar.append(
        el(
          "div",
          { class: "confirm-bar-actions" },
          el("button", {
            type: "button",
            class: "mk-btn",
            "data-variant": "danger",
            "data-size": "sm",
            "data-action": "account-confirm-exec",
            "data-op": op,
            "data-account-id": acc.id,
            text: isZh() ? "确认执行" : "Confirm",
          }),
          el("button", {
            type: "button",
            class: "mk-btn",
            "data-variant": "ghost",
            "data-size": "sm",
            "data-action": "account-confirm-cancel",
            text: t("common.cancel"),
          }),
        ),
      );
      card.append(bar);
    }

    return card;
  }

  function renderAccountsList() {
    const list = byId("accounts-list");
    const hasAuthoritativeAccounts = status?.ok !== false && Array.isArray(status?.accounts);
    const accounts = hasAuthoritativeAccounts ? status.accounts : lastKnownAccounts;
    const cleanSelect = byId("clean-account");
    if (cleanSelect && hasAuthoritativeAccounts) {
      const preserved = selectedCleanAccount || cleanSelect.value;
      cleanSelect.replaceChildren(el("option", { value: "", text: t("storage.allAccounts") }));
      for (const acc of accounts) {
        cleanSelect.append(el("option", { value: acc.id, text: acc.displayName || acc.id }));
      }
      if (preserved && accounts.some(a => a.id === preserved)) {
        cleanSelect.value = preserved;
        cleanAccountUnconfirmed = false;
      } else if (preserved) {
        cleanSelect.append(
          el("option", {
            value: preserved,
            text: isZh() ? `${preserved}（状态未确认，请重新选择）` : `${preserved} (status unconfirmed, please reselect)`,
          }),
        );
        cleanSelect.value = preserved;
        cleanAccountUnconfirmed = true;
      } else {
        cleanSelect.value = "";
        cleanAccountUnconfirmed = false;
      }
    }

    if (accounts.length === 0) {
      list.replaceChildren(
        el(
          "div",
          { class: "mk-empty" },
          el("mk-icon", { name: "users", size: "24" }),
          el("strong", { text: isZh() ? "尚未接入 Telegram 账号" : "No Telegram accounts connected yet" }),
          el("p", {
            class: "note",
            text: isZh()
              ? "点击上方「添加账号」，支持接入 Bot 或个人号（扫码 / 手机号）。"
              : 'Click "Add Account" above to connect a Bot or personal account (QR / phone).',
          }),
        ),
      );
      return;
    }

    list.replaceChildren(...accounts.map(buildAccountCard));
  }

  function matchesSavedProxyTarget(mode, host, port, username) {
    if (!proxySaved) return false;
    if ((proxySaved.mode || "system") !== mode) return false;
    if ((proxySaved.host || "") !== host) return false;
    if (Number(proxySaved.port || 0) !== Number(port || 0)) return false;
    if (mode !== "mtproxy" && (proxySaved.username || "") !== username) return false;
    return true;
  }

  function updateProxyFieldVisibility() {
    const mode = byId("proxy-mode").value;
    const isSystem = mode === "system";
    const isAutoOrDirect = isSystem || mode === "direct";
    const isMTProxy = mode === "mtproxy";
    byId("proxy-endpoint-fields").hidden = isAutoOrDirect;
    byId("proxy-auth-fields").hidden = isAutoOrDirect || isMTProxy;
    byId("proxy-secret-field").hidden = !isMTProxy;
    byId("proxy-mtproxy-note").hidden = !isMTProxy;

    const systemNote = byId("proxy-system-note");
    if (systemNote) {
      systemNote.hidden = !isSystem;
      if (isSystem) {
        const eff = proxySaved?.effective;
        if (eff && eff !== "direct") {
          setText(
            systemNote,
            isZh() ? `当前已检测到系统代理：${eff}` : `Detected system proxy: ${eff}`,
          );
        } else if (eff === "direct") {
          setText(
            systemNote,
            isZh()
              ? "未检测到系统代理或环境变量代理，当前将直连 Telegram。"
              : "No system or environment proxy detected; connecting directly to Telegram.",
          );
        } else {
          setText(
            systemNote,
            isZh()
              ? "将自动读取系统代理或环境变量代理（HTTPS_PROXY / ALL_PROXY）。"
              : "Automatically reads system proxy settings or environment variables (HTTPS_PROXY / ALL_PROXY).",
          );
        }
      }
    }

    const host = byId("proxy-host").value.trim();
    const port = parseOptionalPositiveInt(byId("proxy-port").value);
    const username = byId("proxy-username").value.trim();
    const sameTarget = !Number.isNaN(port) && matchesSavedProxyTarget(mode, host, port, username);

    const passInput = byId("proxy-password");
    const secretInput = byId("proxy-secret");
    passInput.placeholder = sameTarget && proxySaved?.hasPassword
      ? (isZh() ? "已保存密码（留空保持不变）" : "Password saved (leave blank to keep)")
      : (isZh() ? "留空表示无需密码" : "Leave blank if not required");
    secretInput.placeholder = sameTarget && proxySaved?.hasSecret
      ? (isZh() ? "已保存密钥（留空保持不变）" : "Secret saved (leave blank to keep)")
      : (isZh() ? "输入十六进制或 Base64 Secret" : "Enter hex or Base64 secret");
  }

  function renderProxySummary(proxy, { forceForm = false } = {}) {
    if (!proxy) {
      renderOverviewProxyCard(proxySaved);
      return;
    }
    const prevSaved = proxySaved;
    proxySaved = proxy;
    const savedSecretChanged =
      Boolean(prevSaved) &&
      (Boolean(prevSaved.hasPassword) !== Boolean(proxy.hasPassword) ||
        Boolean(prevSaved.hasSecret) !== Boolean(proxy.hasSecret));
    const badge = byId("proxy-secret-badge");
    if (proxy.hasPassword) {
      badge.dataset.tone = "success";
      setText(badge, isZh() ? "已保存代理密码（不回显）" : "Proxy password saved (hidden)");
    } else if (proxy.hasSecret) {
      badge.dataset.tone = "success";
      setText(badge, isZh() ? "已保存 MTProxy Secret（不回显）" : "MTProxy secret saved (hidden)");
    } else {
      badge.dataset.tone = "neutral";
      setText(badge, isZh() ? "无已保存凭据" : "No saved credentials");
    }
    if (forceForm || !proxyFormDirty) {
      const nextMode = proxy.mode || "system";
      const nextHost = proxy.host || "";
      const nextPort = proxy.port ? String(proxy.port) : "";
      const nextUsername = proxy.username || "";
      const changed =
        byId("proxy-mode").value !== nextMode ||
        byId("proxy-host").value !== nextHost ||
        byId("proxy-port").value !== nextPort ||
        byId("proxy-username").value !== nextUsername;
      byId("proxy-mode").value = nextMode;
      byId("proxy-host").value = nextHost;
      byId("proxy-port").value = nextPort;
      byId("proxy-username").value = nextUsername;
      clearProxySecretInputs();
      if (forceForm || changed || savedSecretChanged) invalidateProxyTest();
      proxyFormDirty = false;
    } else if (savedSecretChanged) {
      invalidateProxyTest();
    }
    updateProxyFieldVisibility();
    renderOverviewProxyCard(proxy);
  }

  function renderStorageStats() {
    const overviewTotal = byId("overview-storage-total");
    const overviewBar = byId("overview-storage-bar");
    const overviewBreakdown = byId("overview-storage-breakdown");

    if (!storageData) {
      setText(overviewTotal, "—");
      renderStorageBar(overviewBar, 0, 0);
      setText(
        overviewBreakdown,
        storageFailed
          ? (isZh() ? "暂无法读取存储统计" : "Storage stats unavailable")
          : t("overviewStorage.loading"),
      );
      return;
    }

    const total = Number(storageData.totalBytes || 0);
    const db = Number(storageData.dbBytes || 0);
    const media = Number(storageData.mediaCacheBytes || 0);

    setText(overviewTotal, formatBytes(total));
    renderStorageBar(overviewBar, db, media);
    setText(
      overviewBreakdown,
      isZh()
        ? `数据库 ${formatBytes(db)} · 媒体 ${formatBytes(media)}`
        : `Database ${formatBytes(db)} · Media ${formatBytes(media)}`,
    );

    setText(byId("storage-total"), formatBytes(total));
    setText(byId("storage-db"), formatBytes(db));
    setText(byId("storage-media"), formatBytes(media));
    renderStorageBar(byId("storage-bar"), db, media);

    const container = byId("storage-accounts-list");
    const items = Array.isArray(storageData.accounts) ? storageData.accounts : [];
    const accountsByID = new Map(getKnownAccounts().map(a => [a.id, a]));
    if (items.length === 0) {
      container.replaceChildren(
        el("p", { class: "note", text: isZh() ? "暂无分账号存储数据。" : "No per-account storage data yet." }),
      );
      return;
    }
    container.replaceChildren(
      ...items.map(item => {
        const acc = accountsByID.get(item.accountID);
        const displayName = acc?.displayName || item.accountID;
        const showSubID = Boolean(acc?.displayName && acc.displayName !== item.accountID);
        const quota = Number(acc?.mediaQuotaBytes || 0);
        const used = Number(item.mediaBytes || 0);
        const pct = quota > 0 ? Math.min(100, Math.round((used / quota) * 100)) : 0;
        const quotaTone = pct >= 95 ? "danger" : pct >= 80 ? "warning" : "normal";
        let quotaBarNode = null;
        if (quota > 0) {
          const quotaFill = el("div", { class: "quota-fill" });
          quotaFill.style.width = `${pct}%`;
          if (quotaTone !== "normal") quotaFill.dataset.tone = quotaTone;
          quotaBarNode = el(
            "div",
            {
              class: "quota-track storage-quota-bar",
              role: "progressbar",
              "aria-label": isZh() ? `${displayName} 媒体缓存配额` : `${displayName} media cache quota`,
              "aria-valuenow": String(pct),
              "aria-valuemin": "0",
              "aria-valuemax": "100",
            },
            quotaFill,
          );
        }

        const usageText = quota > 0
          ? (isZh()
            ? `数据库 ${formatBytes(item.dbBytes)} · 媒体 ${formatBytes(used)} / ${formatBytes(quota)}`
            : `DB ${formatBytes(item.dbBytes)} · Media ${formatBytes(used)} / ${formatBytes(quota)}`)
          : (isZh()
            ? `数据库 ${formatBytes(item.dbBytes)} · 媒体缓存 ${formatBytes(used)}`
            : `DB ${formatBytes(item.dbBytes)} · Media Cache ${formatBytes(used)}`);

        return el(
          "div",
          { class: "list-item" },
          el(
            "div",
            { class: "list-item-head" },
            el(
              "div",
              { class: "title" },
              el("span", { class: "list-item-title", text: displayName }),
              showSubID ? el("span", { class: "list-item-meta", text: item.accountID }) : null,
            ),
            el("span", { class: "list-item-meta num", text: usageText }),
          ),
          quotaBarNode,
        );
      }),
    );
  }

  function renderAll({ preserveProxy = false } = {}) {
    if (!status) {
      showView("boot-view");
      byId("boot-loading").hidden = Boolean(bootError);
      byId("boot-error").hidden = !bootError;
      if (bootError) {
        setText(byId("boot-reason"), localizeError(bootError, "Failed to load plugin status.", "无法读取插件状态。"));
        setText(byId("boot-diagnostic"), JSON.stringify({ code: bootError.code, message: bootError.message, hint: bootError.hint, exitCode: bootError.exitCode }, null, 2));
      }
      syncHostHeader();
      return;
    }
    if (status.installed === false) {
      showView("onboarding-view");
      renderOnboarding();
      syncHostHeader();
      return;
    }
    showView("workspace-view");
    syncLayoutMode(false);
    renderDaemonSection();
    renderOverviewAccountsCard();
    renderAccountsList();
    const proxyToRender = preserveProxy ? (proxySaved || status.proxy) : status.proxy;
    if (proxyToRender) renderProxySummary(proxyToRender);
    else renderOverviewProxyCard(proxySaved);
    renderStorageStats();
    syncHostHeader();
  }

  function applyLocale(rawLocale) {
    const next = normalizeLocale(rawLocale);
    const changed = next !== currentLocale;
    currentLocale = next;
    applyStaticTranslations();
    if (changed) {
      renderAll({ preserveProxy: true });
      if (authFlow?.mode === "phone" && authFlow.step === "code") {
        renderPhoneCodeChannels(authFlow.codeType);
        const hints = CODE_TYPE_HINTS[currentLocale] || CODE_TYPE_HINTS.en;
        setText(byId("phone-code-hint"), hints[authFlow.codeType] || hints.other);
        syncPhoneResendButton();
      } else if (authFlow?.step === "2fa") {
        setText(
          byId("twofa-hint-text"),
          authFlow.passwordHint
            ? (isZh() ? `密码提示：${authFlow.passwordHint}` : `Password hint: ${authFlow.passwordHint}`)
            : (isZh() ? "该账号开启了云端两步验证，请输入密码继续。" : "This account has 2FA enabled. Enter your password to continue."),
        );
      } else if (authFlow?.mode === "qr") {
        updateQRCountdown(authFlow.expiresAt);
      }
      renderAllPanelErrors();
      renderBotVerifyResult();
      renderProxyTestResult();
      rerenderNotice();
      updateProxyFieldVisibility();
    }
  }

  /* ---------------- Auth Flow Helpers ---------------- */

  function enterTwoFAStep(passwordHint) {
    if (authFlow) authFlow.step = "2fa";
    stopQRTimers();
    stopPhoneResendTimer();
    byId("qr-active-box").hidden = true;
    byId("phone-step-code").hidden = true;
    byId("wizard-2fa").hidden = false;
    setText(
      byId("twofa-hint-text"),
      passwordHint
        ? (isZh() ? `密码提示：${passwordHint}` : `Password hint: ${passwordHint}`)
        : (isZh() ? "该账号开启了云端两步验证，请输入密码继续。" : "This account has 2FA enabled. Enter your password to continue."),
    );
    const pwdInput = byId("twofa-password-input");
    pwdInput.value = "";
    pwdInput.focus();
  }

  function isQRPaneVisible() {
    return Boolean(
      status?.installed &&
      isViewVisible() &&
      activeTab === "accounts" &&
      wizardOpen &&
      wizardTab === "qr",
    );
  }

  function updateQRDisplay(qrURI, expiresAt) {
    const wrap = byId("qr-svg-wrap");
    try {
      wrap.replaceChildren(buildQRSvgElement(qrURI));
    } catch (err) {
      setWizardError({ err, fallbackEn: "Failed to render QR code locally.", fallbackZh: "无法本地渲染二维码。" });
    }
    updateQRCountdown(expiresAt);
  }

  function updateQRCountdown(expiresAt) {
    const node = byId("qr-countdown");
    if (!expiresAt) {
      setText(node, t("wizard.qrAutoRefresh"));
      return;
    }
    const ms = Date.parse(expiresAt) - Date.now();
    if (Number.isNaN(ms)) {
      setText(node, t("wizard.qrWaiting"));
      return;
    }
    const sec = Math.max(0, Math.ceil(ms / 1000));
    setText(
      node,
      sec > 0
        ? (isZh() ? `二维码有效期剩余 ${sec} 秒（过期自动刷新）` : `QR code expires in ${sec}s (auto-refreshes)`)
        : (isZh() ? "二维码已过期，正在获取新二维码…" : "QR code expired, fetching a new one…"),
    );
  }

  function syncQRTimers() {
    const shouldRun = Boolean(
      authFlow &&
      authFlow.mode === "qr" &&
      authFlow.step !== "2fa" &&
      !authFlow.failed &&
      isQRPaneVisible(),
    );
    if (!shouldRun) {
      stopQRTimers();
      return;
    }
    updateQRCountdown(authFlow.expiresAt);
    if (!qrCountdownTimer) {
      qrCountdownTimer = setInterval(() => {
        if (!authFlow || authFlow.mode !== "qr" || authFlow.failed || !isQRPaneVisible()) {
          stopQRTimers();
          return;
        }
        updateQRCountdown(authFlow.expiresAt);
        const expMs = Date.parse(authFlow.expiresAt || "");
        if (!Number.isNaN(expMs) && Date.now() >= expMs && !qrRefreshing && !qrPolling) {
          void pollQRFlow();
        }
      }, 1000);
    }
    if (!qrPollTimer) {
      qrPollTimer = setInterval(() => {
        if (!authFlow || authFlow.mode !== "qr" || authFlow.failed || !isQRPaneVisible()) {
          stopQRTimers();
          return;
        }
        if (!qrRefreshing && !qrPolling) {
          void pollQRFlow();
        }
      }, QR_POLL_MS);
    }
  }

  async function refreshQRFlow() {
    if (!authFlow || authFlow.mode !== "qr" || qrRefreshing) return;
    const epoch = ++qrFlowEpoch;
    const oldSessionID = authFlow.authSessionID;
    const startPayload = authFlow.qrStartPayload || {};
    authFlow.epoch = epoch;
    authFlow.authSessionID = "";
    authFlow.step = "scan";
    authFlow.failed = false;
    authFlow.passwordHint = "";
    stopQRTimers();
    qrPolling = false;
    qrRefreshing = true;
    byId("wizard-2fa").hidden = true;
    byId("twofa-password-input").value = "";
    byId("qr-active-box").hidden = false;
    setWizardError("");
    setText(byId("qr-status-text"), isZh() ? "正在刷新二维码…" : "Refreshing QR code…");
    try {
      if (oldSessionID) {
        try {
          await call("account-auth-qr-cancel", { authSessionID: oldSessionID });
        } catch {}
      }
      if (epoch !== qrFlowEpoch || !authFlow || authFlow.mode !== "qr") return;
      const res = await call("account-auth-qr-start", startPayload);
      if (epoch !== qrFlowEpoch || !wizardOpen || wizardTab !== "qr" || !authFlow || authFlow.mode !== "qr") {
        if (res?.authSessionID) {
          void call("account-auth-qr-cancel", { authSessionID: res.authSessionID }).catch(() => {});
        }
        return;
      }
      authFlow.authSessionID = res.authSessionID;
      authFlow.qrURI = res.qrURI;
      authFlow.expiresAt = res.expiresAt;
      authFlow.failed = false;
      authFlow.step = "scan";
      byId("wizard-2fa").hidden = true;
      byId("qr-active-box").hidden = false;
      setWizardError("");
      setText(byId("qr-status-text"), t("wizard.qrWaiting"));
      updateQRDisplay(res.qrURI, res.expiresAt);
      syncQRTimers();
    } catch (err) {
      if (epoch === qrFlowEpoch && authFlow && authFlow.mode === "qr") {
        authFlow.failed = true;
        stopQRTimers();
        setWizardError({ err, fallbackEn: "Failed to refresh QR code. Please retry.", fallbackZh: "刷新二维码失败，请重试。" });
      }
    } finally {
      if (epoch === qrFlowEpoch) qrRefreshing = false;
    }
  }

  async function pollQRFlow() {
    if (!authFlow || authFlow.mode !== "qr" || authFlow.failed || qrPolling || qrRefreshing || !isQRPaneVisible()) return;
    const epoch = authFlow.epoch;
    const sessionID = authFlow.authSessionID;
    if (!sessionID) return;
    const isCurrentPoll = () =>
      epoch === qrFlowEpoch &&
      Boolean(authFlow && authFlow.mode === "qr" && authFlow.authSessionID === sessionID);
    qrPolling = true;
    try {
      const res = await call("account-auth-qr-poll", { authSessionID: sessionID });
      if (!isCurrentPoll()) return;
      if (res.state === "pending_scan") {
        if (res.qrURI && res.qrURI !== authFlow.qrURI) {
          authFlow.qrURI = res.qrURI;
          authFlow.expiresAt = res.expiresAt || authFlow.expiresAt;
          updateQRDisplay(authFlow.qrURI, authFlow.expiresAt);
        } else if (res.expiresAt) {
          authFlow.expiresAt = res.expiresAt;
          updateQRCountdown(authFlow.expiresAt);
        }
      } else if (res.state === "expired") {
        qrPolling = false;
        if (isQRPaneVisible()) {
          await refreshQRFlow();
        }
        return;
      } else if (res.state === "need_password") {
        authFlow.passwordHint = res.passwordHint || "";
        setWizardError("");
        enterTwoFAStep(authFlow.passwordHint);
      } else if (res.state === "authorized") {
        resetAuthFlowState();
        setWizardOpen(false);
        const accName = res.account?.displayName || res.account?.id || "";
        notify(
          isZh() ? `已成功添加个人号：${accName}` : `Personal account added: ${accName}`,
          "success",
        );
        await refreshStatus();
      } else if (res.state === "failed") {
        authFlow.failed = true;
        stopQRTimers();
        setWizardError({
          err: res,
          fallbackEn: 'QR login failed. Click "Refresh Now" to generate a new QR code.',
          fallbackZh: "扫码登录失败，请点击「立即刷新」重新生成二维码。",
        });
      }
    } catch (err) {
      if (!isCurrentPoll()) return;
      authFlow.failed = true;
      stopQRTimers();
      setWizardError({
        err,
        fallbackEn: 'Failed to poll QR status. Click "Refresh Now" to retry.',
        fallbackZh: "轮询扫码状态失败，请点击「立即刷新」重试。",
      });
    } finally {
      if (isCurrentPoll()) qrPolling = false;
    }
  }

  function syncPhoneResendButton() {
    const btn = byId("btn-phone-resend");
    if (!btn) return;
    const remain = phoneResendUntil > 0 ? Math.ceil((phoneResendUntil - Date.now()) / 1000) : 0;
    if (remain > 0) {
      btn.disabled = true;
      btn.textContent = `${t("wizard.resend")} (${remain}s)`;
    } else {
      phoneResendUntil = 0;
      btn.disabled = busy;
      btn.textContent = t("wizard.resend");
      if (phoneResendTimer) {
        clearInterval(phoneResendTimer);
        phoneResendTimer = null;
      }
    }
  }

  function startPhoneResendCountdown(seconds) {
    if (phoneResendTimer) {
      clearInterval(phoneResendTimer);
      phoneResendTimer = null;
    }
    const sec = Number(seconds || 0);
    phoneResendUntil = sec > 0 ? Date.now() + sec * 1000 : 0;
    syncPhoneResendButton();
    if (sec > 0) {
      phoneResendTimer = setInterval(syncPhoneResendButton, 1000);
    }
  }

  async function cancelActiveAuthFlow() {
    const id = authFlow?.authSessionID;
    resetAuthFlowState();
    if (id) {
      try {
        await call("account-auth-qr-cancel", { authSessionID: id });
      } catch {}
    }
  }

  /* ---------------- Data Loaders ---------------- */

  async function refreshStatus() {
    if (reading) {
      pendingRefresh = true;
      return;
    }
    reading = true;
    try {
      const next = await window.morning.call("status", {});
      if (next?.ok !== false && Array.isArray(next?.accounts)) {
        lastKnownAccounts = next.accounts;
      }
      status = next;
      bootError = null;
      renderAll();
      if (status?.installed && (activeTab === "overview" || activeTab === "storage") && !storageFetched && !storageLoading) {
        void loadStorageStats({ silent: true });
      }
    } catch (err) {
      if (!status) {
        bootError = err;
        renderAll();
      } else {
        notify(localizeError(err, "Failed to refresh status.", "刷新状态失败。"), "warning");
      }
    } finally {
      reading = false;
      syncPolling();
      if (pendingRefresh) {
        pendingRefresh = false;
        void refreshStatus();
      }
    }
  }

  async function loadProxy({ silent = false } = {}) {
    try {
      const res = await call("proxy-get", {});
      if (res?.proxy) renderProxySummary(res.proxy);
    } catch (err) {
      if (!silent) notify(localizeError(err, "Failed to load proxy settings.", "读取代理配置失败。"), "warning");
    }
  }

  async function loadStorageStats({ silent = false } = {}) {
    const seq = ++storageReqSeq;
    storageLoading = true;
    storageFailed = false;
    try {
      const res = await call("storage-stats", {});
      if (seq !== storageReqSeq) return;
      storageData = res;
      storageFetched = true;
      storageFailed = false;
      renderStorageStats();
    } catch (err) {
      if (seq !== storageReqSeq) return;
      storageFailed = true;
      renderStorageStats();
      if (!silent) notify(localizeError(err, "Failed to load storage statistics.", "读取存储统计失败。"), "warning");
    } finally {
      if (seq === storageReqSeq) storageLoading = false;
    }
  }

  /* ---------------- Polling ---------------- */

  function isViewVisible() {
    return !document.hidden && hostVisible;
  }

  function hasTransitionalState() {
    const phase = status?.service?.phase;
    if (phase === "starting" || phase === "restarting") return true;
    return (status?.accounts || []).some(
      a => a.connectionState === "connecting" || a.connectionState === "reconnecting",
    );
  }

  function stopPolling() {
    if (pollTimer) {
      clearInterval(pollTimer);
      pollTimer = null;
    }
    pollIntervalMs = 0;
  }

  function syncPolling() {
    if (!isViewVisible() || !status?.installed) {
      stopPolling();
      return;
    }
    const nextMs = hasTransitionalState() ? TRANSITIONAL_POLL_MS : IDLE_POLL_MS;
    if (pollTimer && pollIntervalMs === nextMs) return;
    stopPolling();
    pollIntervalMs = nextMs;
    pollTimer = setInterval(() => {
      if (!busy && !reading && isViewVisible()) void refreshStatus();
    }, nextMs);
  }

  function handleVisibilityChange(nextHostVisible) {
    const wasVisible = effectiveVisible;
    if (typeof nextHostVisible === "boolean") hostVisible = nextHostVisible;
    effectiveVisible = isViewVisible();
    if (!effectiveVisible) {
      stopPolling();
      stopQRTimers();
      return;
    }
    syncPolling();
    syncQRTimers();
    if (!wasVisible) void refreshStatus();
  }

  function cleanupAll() {
    stopPolling();
    stopAuthTimers();
    clearTimeout(noticeTimer);
    noticeTimer = null;
  }

  /* ---------------- Actions ---------------- */

  function collectProxyFormInput({ includeUseSaved = false } = {}) {
    const mode = byId("proxy-mode").value;
    const payload = { mode };
    if (mode === "system" || mode === "direct") return payload;

    const host = byId("proxy-host").value.trim();
    const port = parseOptionalPositiveInt(byId("proxy-port").value);
    if (!host) throw makeCodedError("proxy_url_invalid", "Please enter a proxy host.");
    if (!port || Number.isNaN(port) || port > 65535) {
      throw makeCodedError("proxy_url_invalid", "Please enter a valid proxy port (1–65535).");
    }
    payload.host = host;
    payload.port = port;

    if (mode === "mtproxy") {
      const secret = byId("proxy-secret").value.trim();
      if (secret) payload.secret = secret;
      else if (includeUseSaved && proxySaved?.hasSecret && matchesSavedProxyTarget(mode, host, port, "")) {
        payload.useSavedSecret = true;
      }
    } else {
      const username = byId("proxy-username").value.trim();
      const password = byId("proxy-password").value;
      if (username) payload.username = username;
      if (password) payload.password = password;
      else if (includeUseSaved && proxySaved?.hasPassword && matchesSavedProxyTarget(mode, host, port, username)) {
        payload.useSavedSecret = true;
      }
    }
    return payload;
  }

  async function handleAction(action, target) {
    if (action === "open-sidebar") {
      setSplitSidebarOpen(true);
      return;
    }
    if (action === "dismiss-copy") {
      byId("manual-copy").hidden = true;
      byId("selected-text").value = "";
      return;
    }
    if (action === "boot-details") {
      const panel = byId("boot-details-panel");
      panel.hidden = !panel.hidden;
      target.setAttribute("aria-expanded", String(!panel.hidden));
      return;
    }
    if (action === "daemon-details") {
      const panel = byId("daemon-details-panel");
      if (panel) {
        panel.hidden = !panel.hidden;
        target?.setAttribute("aria-expanded", String(!panel.hidden));
        if (target) setText(target, panel.hidden ? t("common.details") : t("common.collapse"));
      }
      return;
    }
    if (action === "copy-boot") {
      await copyText(byId("boot-diagnostic").textContent, isZh() ? "诊断信息已复制。" : "Diagnostics copied.");
      return;
    }
    if (action === "copy-install-cmd") {
      await copyText(byId("install-cmd-pre").textContent, isZh() ? "安装检查命令已复制。" : "Verification command copied.");
      return;
    }
    if (action === "copy-daemon-failure") {
      await copyText(status?.service?.failure || "", isZh() ? "守护进程诊断已复制。" : "Daemon diagnostic copied.");
      return;
    }
    if (action === "toggle-add-wizard") {
      setWizardOpen(!wizardOpen);
      return;
    }
    if (action === "close-add-wizard") {
      setWizardOpen(false);
      return;
    }
    if (action === "switch-to-qr") {
      selectWizardTab("qr");
      return;
    }
    if (action === "open-channel") {
      const chID = target.dataset.channelId;
      if (chID && typeof window.morning?.ui?.openPage === "function") {
        await window.morning.ui.openPage(`channel:${chID}`);
      }
      return;
    }
    if (action === "account-confirm") {
      pendingAccountConfirm = { id: target.dataset.accountId, action: target.dataset.op };
      renderAccountsList();
      return;
    }
    if (action === "account-confirm-cancel") {
      pendingAccountConfirm = null;
      renderAccountsList();
      return;
    }
    if (action === "qr-cancel" || action === "auth-cancel") {
      await cancelActiveAuthFlow();
      return;
    }
    if (action === "phone-change-number") {
      await cancelActiveAuthFlow();
      byId("phone-number-input")?.focus();
      return;
    }

    if (busy) return;
    busy = true;
    if (target) target.disabled = true;

    try {
      switch (action) {
        case "boot-retry":
        case "recheck-install":
        case "refresh-status":
          await refreshStatus();
          break;

        case "engine-install": {
          const res = await call("engine-install", {});
          notify(
            isZh()
              ? `已安装 Telegram 引擎 ${formatVer(res.version)}。`
              : `Installed Telegram engine ${formatVer(res.version)}.`,
            "success",
          );
          await refreshStatus();
          break;
        }

        case "engine-update-check": {
          const res = await call("engine-update", { action: "check" });
          engineUpdateInfo = res;
          renderDaemonSection();
          if (res.updateAvailable) {
            notify(
              isZh()
                ? `发现 Telegram 引擎新版本 ${formatVer(res.latestVersion)}。`
                : `New Telegram engine version ${formatVer(res.latestVersion)} available.`,
              "neutral",
            );
          } else {
            const ver = formatVer(res.currentVersion || status?.version || "");
            notify(
              isZh()
                ? `当前 Telegram 引擎（${ver}）已是最新版本。`
                : `Telegram engine (${ver}) is already up to date.`,
              "success",
            );
          }
          break;
        }

        case "engine-update-apply": {
          const res = await call("engine-update", { action: "apply" });
          engineUpdateInfo = null;
          if (res.restartError) {
            notify(res.restartError, "warning");
          } else if (res.updated) {
            notify(
              res.restarted
                ? (isZh()
                  ? `Telegram 引擎已更新至 ${formatVer(res.version)} 并自动重启。`
                  : `Telegram engine updated to ${formatVer(res.version)} and restarted.`)
                : (isZh()
                  ? `Telegram 引擎已更新至 ${formatVer(res.version)}。`
                  : `Telegram engine updated to ${formatVer(res.version)}.`),
              "success",
            );
          } else {
            notify(
              isZh()
                ? `当前 Telegram 引擎（${formatVer(res.version)}）已是最新版本。`
                : `Telegram engine (${formatVer(res.version)}) is already up to date.`,
              "success",
            );
          }
          await refreshStatus();
          break;
        }

        case "daemon-start":
        case "daemon-stop":
        case "daemon-restart": {
          const op = action.replace("daemon-", "");
          await call("daemon-control", { action: op });
          notify(
            op === "start"
              ? (isZh() ? "守护进程启动指令已下发。" : "Daemon start requested.")
              : op === "stop"
                ? (isZh() ? "守护进程已停止。" : "Daemon stopped.")
                : (isZh() ? "守护进程正在重启。" : "Daemon restarting."),
            "success",
          );
          await refreshStatus();
          break;
        }

        case "bot-verify": {
          const seq = ++botVerifySeq;
          setWizardError("");
          clearBotVerifyResult();
          const botToken = byId("bot-token-input").value.trim();
          if (!botToken) throw makeCodedError("bot_token_required");
          const isCurrentVerify = () =>
            seq === botVerifySeq &&
            byId("bot-token-input").value.trim() === botToken &&
            wizardOpen &&
            activeTab === "accounts" &&
            wizardTab === "bot";
          let res;
          try {
            res = await call("account-verify-bot", { botToken });
          } catch (err) {
            if (isCurrentVerify()) {
              setWizardError({
                err,
                fallbackEn: "Bot Token verification failed. Please try again.",
                fallbackZh: "Bot Token 验证失败，请重试。",
              });
            }
            break;
          }
          if (!isCurrentVerify()) break;
          botVerifyResult = res;
          renderBotVerifyResult();
          break;
        }

        case "bot-add": {
          botVerifySeq++;
          setWizardError("");
          clearBotVerifyResult();
          const botToken = byId("bot-token-input").value.trim();
          const label = byId("bot-label-input").value.trim();
          byId("bot-token-input").value = "";
          if (!botToken) throw makeCodedError("bot_token_required");
          const res = await call("account-add-bot", { botToken, ...(label ? { label } : {}) });
          byId("bot-label-input").value = "";
          setWizardOpen(false);
          const accName = res.account?.displayName || res.account?.id || "";
          notify(isZh() ? `已添加 Bot：${accName}` : `Bot added: ${accName}`, "success");
          await refreshStatus();
          break;
        }

        case "qr-start": {
          setWizardError("");
          const label = byId("qr-label-input").value.trim();
          const startPayload = {
            ...(label ? { label } : {}),
          };
          const epoch = ++qrFlowEpoch;
          const res = await call("account-auth-qr-start", startPayload);
          if (epoch !== qrFlowEpoch || !wizardOpen || wizardTab !== "qr") {
            if (res?.authSessionID) {
              void call("account-auth-qr-cancel", { authSessionID: res.authSessionID }).catch(() => {});
            }
            break;
          }
          authFlow = {
            mode: "qr",
            epoch,
            step: "scan",
            failed: false,
            authSessionID: res.authSessionID,
            qrURI: res.qrURI,
            expiresAt: res.expiresAt,
            qrStartPayload: startPayload,
          };
          byId("qr-start-form").hidden = true;
          byId("qr-active-box").hidden = false;
          setText(byId("qr-status-text"), t("wizard.qrWaiting"));
          updateQRDisplay(res.qrURI, res.expiresAt);
          syncQRTimers();
          break;
        }

        case "qr-refresh":
          await refreshQRFlow();
          break;

        case "phone-start": {
          setWizardError("");
          phoneFallbackError = null;
          byId("phone-fallback-qr").hidden = true;
          const phone = byId("phone-number-input").value.trim();
          const label = byId("phone-label-input").value.trim();
          if (!phone) throw makeCodedError("phone_required");
          const res = await call("account-auth-phone-start", {
            phone,
            ...(label ? { label } : {}),
          });
          handlePhoneFlowResponse(res, { phoneMasked: maskPhoneNumber(phone) });
          break;
        }

        case "phone-submit-code": {
          setWizardError("");
          const code = byId("phone-code-input").value.trim();
          byId("phone-code-input").value = "";
          if (!authFlow?.authSessionID) throw makeCodedError("auth_flow_required");
          if (!code) {
            throw makeLocalizedError("Please enter the verification code.", "请输入验证码。", "invalid_argument");
          }
          const res = await call("account-auth-phone-code", {
            authSessionID: authFlow.authSessionID,
            code,
          });
          handlePhoneFlowResponse(res);
          break;
        }

        case "phone-resend": {
          setWizardError("");
          if (phoneResendUntil > Date.now()) break;
          if (!authFlow?.authSessionID) throw makeCodedError("auth_flow_required");
          const res = await call("account-auth-phone-resend", { authSessionID: authFlow.authSessionID });
          handlePhoneFlowResponse(res);
          if (res?.state !== "failed" && !res?.code) {
            notify(isZh() ? "已重新发送登录验证码。" : "Verification code resent.", "neutral");
          }
          break;
        }

        case "submit-2fa": {
          setWizardError("");
          const password = byId("twofa-password-input").value;
          byId("twofa-password-input").value = "";
          if (!authFlow?.authSessionID) throw makeCodedError("auth_flow_required");
          if (!password) {
            throw makeLocalizedError("Please enter the two-factor authentication password.", "请输入两步验证密码。", "invalid_argument");
          }
          const res = await call("account-auth-2fa", {
            authSessionID: authFlow.authSessionID,
            password,
          });
          if (res.state === "need_password") {
            setWizardError({
              err: res,
              fallbackEn: "Please re-enter your two-factor authentication password.",
              fallbackZh: "请重试输入两步验证密码。",
            });
            byId("twofa-password-input").focus();
          } else if (res.state === "authorized") {
            resetAuthFlowState();
            setWizardOpen(false);
            const accName = res.account?.displayName || res.account?.id || "";
            notify(
              isZh() ? `已成功添加个人号：${accName}` : `Personal account added: ${accName}`,
              "success",
            );
            await refreshStatus();
          } else {
            resetAuthFlowState();
            setWizardError({
              err: res,
              fallbackEn: "Two-factor authentication failed. Please sign in again.",
              fallbackZh: "两步验证失败，请重新发起登录。",
            });
          }
          break;
        }

        case "account-op": {
          const id = target.dataset.accountId;
          const op = target.dataset.op;
          const accLabel = resolveAccountLabel(id);
          const opLabel = getAccountActionLabel(op);
          await call("account-control", { id, action: op });
          notify(
            isZh() ? `账号 ${accLabel} 已执行${opLabel}操作。` : `Action "${opLabel}" completed for ${accLabel}.`,
            "success",
          );
          await refreshStatus();
          break;
        }

        case "account-confirm-exec": {
          const id = target.dataset.accountId;
          const op = target.dataset.op;
          const accLabel = resolveAccountLabel(id);
          const opLabel = getAccountActionLabel(op);
          const payload = { id, action: op };
          if (op === "remove") {
            payload.purge = Boolean(byId(`purge-${id}`)?.checked);
          } else if (op === "reset") {
            payload.force = true;
          }
          pendingAccountConfirm = null;
          await call("account-control", payload);
          notify(
            isZh() ? `账号 ${accLabel} 已完成${opLabel}操作。` : `Action "${opLabel}" completed for ${accLabel}.`,
            "success",
          );
          await Promise.all([refreshStatus(), loadStorageStats({ silent: true })]);
          break;
        }

        case "proxy-save": {
          const payload = collectProxyFormInput({ includeUseSaved: false });
          const res = await call("proxy-set", payload);
          clearProxySecretInputs();
          invalidateProxyTest();
          proxyFormDirty = false;
          if (res?.proxy) renderProxySummary(res.proxy, { forceForm: true });
          notify(isZh() ? "全局代理设置已保存。" : "Global proxy settings saved.", "success");
          await refreshStatus();
          break;
        }

        case "proxy-test": {
          const seq = ++proxyTestSeq;
          try {
            const payload = collectProxyFormInput({ includeUseSaved: true });
            proxyTestState = { status: "testing" };
            renderProxyTestResult();
            const res = await call("proxy-test", payload);
            if (seq !== proxyTestSeq) break;
            proxyTestState = { status: "done", result: res };
            renderProxyTestResult();
          } catch (err) {
            if (seq !== proxyTestSeq) break;
            proxyTestState = {
              status: "error",
              error: {
                code: err?.code,
                message: err?.message,
                error: err?.error,
              },
            };
            renderProxyTestResult();
            notify(() => localizeError(err, "Proxy test failed", "代理测试命令执行失败"), "warning");
          }
          break;
        }

        case "storage-refresh":
          setPanelError("storage-error", "");
          await loadStorageStats();
          break;

        case "storage-clean": {
          setPanelError("storage-error", "");
          const targetKind = byId("clean-target").value;
          const account = byId("clean-account").value;
          if (cleanAccountUnconfirmed && account) {
            throw makeLocalizedError(
              "Selected account status is unconfirmed. Refresh and select a target account again.",
              "当前所选账号状态未确认，请先刷新并重新选择清理目标。",
            );
          }
          const daysRaw = byId("clean-days").value.trim();
          const payload = { target: targetKind };
          if (account) payload.account = account;
          if (daysRaw !== "") {
            if (!/^\d+$/.test(daysRaw)) {
              throw makeLocalizedError(
                "Retention days must be a non-negative integer.",
                "保留天数必须为非负整数。",
              );
            }
            payload.olderThanDays = Number.parseInt(daysRaw, 10);
          }
          const res = await call("storage-clean", payload);
          notify(
            isZh()
              ? `清理完成：释放 ${formatBytes(res.freedBytes)}，删除 ${res.removedFiles ?? 0} 个文件。`
              : `Cleanup complete: freed ${formatBytes(res.freedBytes)}, removed ${res.removedFiles ?? 0} file(s).`,
            "success",
          );
          await Promise.all([loadStorageStats({ silent: true }), refreshStatus()]);
          break;
        }
      }
    } catch (err) {
      const msg = localizeError(err);
      if (WIZARD_ACTIONS.has(action) && wizardOpen && activeTab === "accounts") {
        setWizardError({ err });
      } else if (action === "storage-clean" || action === "storage-refresh") {
        setPanelError("storage-error", { err });
        notify(msg, "warning");
      } else {
        notify(msg, "warning");
      }
    } finally {
      busy = false;
      if (target) target.disabled = false;
      syncPhoneResendButton();
      renderDaemonSection();
    }
  }

  function renderPhoneCodeChannels(codeType) {
    const box = byId("phone-code-channel");
    if (!box) return;
    const items = CODE_CHANNELS[currentLocale] || CODE_CHANNELS.en;
    box.replaceChildren(
      ...items.map(item => {
        const active = item.key === codeType;
        return el(
          "div",
          { class: "phone-channel-row", "data-channel": item.key, "data-active": String(active) },
          el("span", { class: "mk-dot", "data-tone": active ? "success" : "neutral", "aria-hidden": "true" }),
          el("span", { text: item.label }),
          el("span", { class: "grow list-item-meta", text: item.desc }),
          active ? el("span", { class: "mk-badge", "data-tone": "success", text: isZh() ? "当前通道" : "Active" }) : null,
        );
      }),
    );
  }

  function handlePhoneFlowResponse(res, opts = {}) {
    if (res.state === "need_code") {
      const phoneMasked =
        opts.phoneMasked ||
        res.phoneMasked ||
        authFlow?.phoneMasked ||
        maskPhoneNumber(byId("phone-number-input")?.value);
      authFlow = {
        mode: "phone",
        step: "code",
        authSessionID: res.authSessionID || authFlow?.authSessionID,
        codeType: res.codeType || authFlow?.codeType || "other",
        phoneMasked,
      };
      byId("phone-step-start").hidden = true;
      byId("phone-step-code").hidden = false;
      phoneFallbackError = null;
      byId("phone-fallback-qr").hidden = true;
      setText(byId("phone-masked-display"), phoneMasked || "—");
      renderPhoneCodeChannels(authFlow.codeType);
      const hintBox = byId("phone-code-hint");
      const hints = CODE_TYPE_HINTS[currentLocale] || CODE_TYPE_HINTS.en;
      setText(hintBox, hints[authFlow.codeType] || hints.other);
      if (res.code || res.error) {
        setWizardError({ err: res });
      } else {
        setWizardError("");
      }
      if (typeof res.resendAfterSeconds === "number" && res.resendAfterSeconds > 0) {
        startPhoneResendCountdown(res.resendAfterSeconds);
      }
      byId("phone-code-input").focus();
    } else if (res.state === "need_password") {
      authFlow = {
        mode: "phone",
        step: "2fa",
        authSessionID: res.authSessionID || authFlow?.authSessionID,
        passwordHint: res.passwordHint || "",
      };
      setWizardError("");
      enterTwoFAStep(authFlow.passwordHint);
    } else if (res.state === "authorized") {
      resetAuthFlowState();
      setWizardOpen(false);
      const accName = res.account?.displayName || res.account?.id || "";
      notify(
        isZh() ? `已成功添加个人号：${accName}` : `Personal account added: ${accName}`,
        "success",
      );
      void refreshStatus();
    } else if (res.state === "failed") {
      stopPhoneResendTimer();
      authFlow = null;
      byId("phone-code-input").value = "";
      byId("phone-step-start").hidden = false;
      byId("phone-step-code").hidden = true;
      byId("wizard-2fa").hidden = true;
      if (PHONE_FALLBACK_CODES.has(res.code)) {
        phoneFallbackError = { code: res.code, message: res.error || res.message };
        renderPhoneFallback();
        setWizardError("");
      } else {
        phoneFallbackError = null;
        byId("phone-fallback-qr").hidden = true;
        setWizardError({
          err: res,
          fallbackEn: "Phone login failed. Check the number or switch to QR login.",
          fallbackZh: "手机号登录失败，请检查手机号或改用扫码登录。",
        });
      }
    }
  }

  /* ---------------- Mount & Event Wiring ---------------- */

  document.addEventListener("click", event => {
    const clickedMore = event.target.closest("details[data-more-menu]");
    for (const menu of document.querySelectorAll("details[data-more-menu]")) {
      if (menu !== clickedMore) menu.removeAttribute("open");
    }
    const navBtn = event.target.closest("button[data-nav]");
    if (navBtn) {
      selectTab(navBtn.dataset.nav);
      return;
    }
    const tabBtn = event.target.closest("button[data-wizard-tab]");
    if (tabBtn) {
      selectWizardTab(tabBtn.dataset.wizardTab);
      return;
    }
    const actionBtn = event.target.closest("button[data-action]");
    if (actionBtn) {
      if (clickedMore) clickedMore.removeAttribute("open");
      void handleAction(actionBtn.dataset.action, actionBtn);
    }
  });

  byId("proxy-mode")?.addEventListener("change", () => {
    proxyFormDirty = true;
    clearProxySecretInputs();
    invalidateProxyTest();
    updateProxyFieldVisibility();
  });

  for (const id of ["proxy-host", "proxy-port", "proxy-username", "proxy-password", "proxy-secret"]) {
    byId(id)?.addEventListener("input", () => {
      proxyFormDirty = true;
      invalidateProxyTest();
      updateProxyFieldVisibility();
    });
  }

  byId("bot-token-input")?.addEventListener("input", () => {
    botVerifySeq++;
    clearBotVerifyResult();
    setWizardError("");
  });

  byId("clean-account")?.addEventListener("change", event => {
    selectedCleanAccount = event.target.value;
    cleanAccountUnconfirmed = false;
    setPanelError("storage-error", "");
  });

  byId("twofa-password-input")?.addEventListener("keydown", event => {
    if (event.key === "Enter" && !event.isComposing) {
      void handleAction("submit-2fa", document.querySelector('[data-action="submit-2fa"]'));
    } else if (event.key === "Escape") {
      void handleAction("auth-cancel");
    }
  });

  byId("phone-code-input")?.addEventListener("keydown", event => {
    if (event.key === "Enter" && !event.isComposing) {
      void handleAction("phone-submit-code", document.querySelector('[data-action="phone-submit-code"]'));
    }
  });

  const workspacePane = byId("workspace-view");
  workspacePane?.addEventListener("mk-sidebar-change", event => {
    if (typeof event?.detail?.docked === "boolean") {
      isDocked = event.detail.docked;
      byId("narrow-topbar").hidden = isDocked;
    }
  });

  if (typeof window.matchMedia === "function") {
    try {
      window.matchMedia(`(min-width: ${DOCK_BREAKPOINT}px)`).addEventListener?.("change", () => syncLayoutMode(false));
    } catch {}
  }
  if (typeof ResizeObserver === "function" && workspacePane) {
    try {
      new ResizeObserver(() => syncLayoutMode(false)).observe(workspacePane);
    } catch {}
  }
  window.addEventListener("resize", () => syncLayoutMode(false));

  window.morning?.onContext?.(ctx => {
    if (ctx && typeof ctx === "object" && "locale" in ctx) {
      applyLocale(ctx.locale);
    }
  });
  window.morning?.onVisibility?.(state => {
    handleVisibilityChange(state !== "hidden");
  });
  window.morning?.onEvent?.(event => {
    if (event && REFRESH_EVENTS.has(event.type) && isViewVisible()) {
      void refreshStatus();
    }
  });
  document.addEventListener("visibilitychange", () => {
    handleVisibilityChange();
  });
  window.addEventListener("pagehide", cleanupAll);
  window.addEventListener("beforeunload", cleanupAll);

  applyStaticTranslations();
  syncLayoutMode(true);
  selectTab("overview");
  void refreshStatus();
})();
