# Private Drop — 项目知识（Agent.md）

> 本文件是本项目的单一事实来源。每个开发任务完成后必须更新。
> 任务书见 `taskbook.md`。中文为第一语言，界面同时支持英文。

## 1. 项目目标
部署在个人 NAS 上的单用户私有消息中转 Web 应用（Private Drop）。所有设备共享同一消息空间；支持文字/图片/视频/音频/文件；PWA；30 天默认保存；收藏不过期；回收站；完善鉴权与设备管理。个人自用优先，避免过度工程化。

## 2. 架构
- **单容器**：Go 后端提供 REST API + WebSocket + 托管前端静态资源，单个二进制。
- **数据**：SQLite（WAL 模式）存元数据；附件以实体文件存于独立挂载目录；SHA-256 去重 + 引用计数。
- **实时**：WebSocket 广播事件（`message.created/updated/deleted`、`upload.*`、`notification`、`device.*`），客户端断线重连并按游标补齐。
- **前端**：React SPA（Vite 构建），构建产物由 Go 嵌入或同容器托管；PWA Service Worker。

## 3. 技术选型（2026-11-19 核实最新稳定版）
| 层 | 技术 | 版本 | 理由 |
|---|---|---|---|
| 后端 | Go | 1.27 | 单静态二进制、低内存、并发好、适合 NAS |
| HTTP | net/http ServeMux | 标准库 | 无额外路由依赖，Go 1.22+ 路径参数 |
| DB | modernc.org/sqlite | v1.62 | 纯 Go 无 CGO，WAL，易静态编译 |
| WebSocket | github.com/coder/websocket | v1.8 | 现代、维护活跃 |
| Passkey | go-webauthn/webauthn | v0.18 | 标准 WebAuthn 实现 |
| TOTP | pquerna/otp | v1.5 | RFC6238 |
| 密码哈希 | golang.org/x/crypto (argon2id) | v0.59 | 抗 GPU 破解 |
| UUID | google/uuid | v1.6 | 实体标识 |
| 前端 | React + TypeScript | 19 / 5.9 | 生态成熟、AI 易维护 |
| 构建 | Vite + plugin-react | 8 / 6 | 快、现代 |
| PWA | vite-plugin-pwa | 2 | Workbox 自动生成 SW |
| 样式 | Tailwind CSS | 4 | 快速、统一 |
| 状态 | Zustand | 5 | 轻量 |
| 路由 | react-router-dom | 7 | 成熟 |
| i18n | i18next + react-i18next | 27 / 18 | 成熟 |
| 测试 | Go testing/httptest + Vitest + Playwright | - | 官方/主流 |

**否决方案**：Redis/MQ/外部 DB（个人自用无必要）、微服务（违反简洁原则）、Next.js/SSR（增加 Node 运行时，破坏单二进制简洁性）、CGO SQLite（静态编译复杂）。

## 4. 目录结构
```
/
├── cmd/server/main.go          # 服务入口
├── cmd/resetpwd/main.go        # CLI 密码重置工具
├── internal/
│   ├── config/                 # 配置加载
│   ├── db/                     # 迁移 + 数据访问
│   ├── auth/                   # 密码/TOTP/Passkey/会话/设备审批
│   ├── api/                    # HTTP handler + 路由 + 中间件
│   ├── ws/                     # WebSocket hub
│   ├── message/                # 消息业务
│   ├── upload/                 # 分片上传任务
│   ├── file/                   # 文件/去重/预览/下载/ZIP
│   ├── search/                 # 搜索
│   ├── notify/                 # 通知
│   ├── clean/                  # 过期/回收站清理
│   ├── linkpreview/            # 链接解析 + SSRF 防护
│   └── audit/                  # 审计/日志
├── web/                        # React 前端源码
│   └── dist/                   # 构建产物（Go embed）
├── migrations/                 # SQL 迁移
├── docs/                       # 文档（见下）
├── compose.yaml
├── .env.example
├── Dockerfile
└── .github/workflows/ci.yml
```

## 5. 数据模型（核心表）
- `users`：id, username, password_hash, totp_secret, passkey_creds, created_at。
- `settings`：key, value（集中配置：保存期限、回收站期限、上传限制、并发数、空间警戒、设备策略、语言、链接解析开关等）。
- `devices`：id, user_id, name, type, ip, created_at, last_active, authorized, revoked_at。
- `sessions`：id(token hash), device_id, user_id, expires_at, created_at。
- `device_requests`：id, device_info, code, status, created_at（新设备审批）。
- `messages`：id, user_id, device_id, text, pinned, favorited, created_at, updated_at, expires_at, deleted_at(回收站), restore_mode。
- `attachments`：id, entity_id(实体文件), name, mime, size, sha256, width, height, favorited, uploaded_at。
- `entity_files`：id, sha256, path, size, mime, ref_count, created_at（去重实体）。
- `message_attachments`：message_id, attachment_id（多对多引用）。
- `tags`：id, name, color, icon, sort, is_system。
- `message_tags`：message_id, tag_id。
- `attachment_tags`：attachment_id, tag_id（可选，附件独立分类）。
- `uploads`：id, filename, size, mime, sha256, total_chunks, chunk_size, uploaded_chunks(JSON), status, message_id, created_at。
- `notifications`：id, type, payload, read, created_at。
- `audit_logs`：id, action, detail, ip, device_id, created_at。
- `link_previews`：id, url, title, description, image_url, created_at。

**引用一致性规则**：实体文件仅在 `ref_count == 0` 且无有效上传任务占用时才可物理删除；删除消息只减引用；回收站/收藏引用仍有效。

## 6. 业务规则
- 保存默认 30 天，从 `created_at` 计；编辑不改创建时间与期限；收藏（消息/附件）不过期。
- 取消收藏后恢复原期限，已过期则进入清理。
- 回收站默认 30 天；恢复时可选“重算期限”或“沿用原始时间”。
- 置顶独立展示，不影响期限。
- 去重：上传前按 SHA-256 查实体，命中则复用并增加引用；并发上传同文件需加锁避免多份实体。
- 分片上传：服务端记录任务与已完成分片，支持跨刷新/跨设备恢复；原文件不可访问时明确提示。
- 空间警戒仅提醒，不自动删除、不自动禁止上传。

## 7. 安全规则
- 初始化向导仅局域网可访问；完成后永久关闭，禁止公网抢注。
- 所有 API（除初始化状态/登录）需鉴权；所有文件预览/下载/链接复制需鉴权且无公开永久链接。
- WebRTC/WS 建连需校验会话令牌。
- 登录只需密码（速率限制保留），不再要求 TOTP，也不做新设备审批：任何设备凭密码即可登录。TOTP/Passkey 仅用于进入管理界面时的二次验证。
- 严格 SSRF 防护（禁私网/环回/元数据/非法协议/DNS 重绑定/重定向绕过）。
- 路径遍历防护：实体文件用 UUID 命名，不接受用户路径。
- 日志不得泄露密码/令牌/TOTP 密钥/Passkey 私钥/文件内容。

## 8. 开发规范
- Go：`gofmt`、标准 error 包装、`context` 透传；不改生成文件。
- TS：严格模式；组件函数式；API 调用集中在 `web/src/api`。
- 每次改动后运行测试（见第 10 节）；改 TS 跑 `tsc --noEmit`；Go 跑 `go vet ./...`。

## 9. API 契约
见 `docs/API_CONTRACT.md`。前后端以该文件为准，任何变更需同步更新。

## 10. 命令
- 后端测试：`go test ./...`
- 前端类型检查：`cd web && npm run typecheck`
- 前端测试：`cd web && npm test`
- 构建：`docker build -t private-drop .`
- 本地运行：`docker compose up -d`

## 11. 部署
- 单容器；内部端口 8080；compose 映射如 `8088:8080`（外部可配）。
- 数据目录 `/data`（含 `db.sqlite` 与 `files/`、`tmp/`），必须独立映射以便 NAS 备份。
- `docker-entrypoint.sh` 以 root 启动，仅修复绑定挂载目录 `/data` 的属主，随后 `su-exec` 降到 UID 10001；容器主进程始终为非 root。
- 公网推荐 Cloudflare Tunnel + Access + HTTPS；应用自身鉴权独立有效。
- 实际生产部署（2026-11-21）：NAS `mufeng@192.168.31.13`（SSH key 免密），compose 目录 `/vol1/1000/temp/docker/private-drop`，容器 `private-drop`（对外端口 31012），镜像跟随 `ghcr.io/mufeng510/private-drop:latest`。首个版本化发布 `v1.0.0`（提交 215729e），GHCR `latest` / `1.0.0` / `1.0` / `sha-215729e` 指向同一 manifest。升级前 `data/` 备份在该目录 `backups/`，旧镜像 ID 记于 `backups/pre-v1.0.0-image.id`。NAS 上 Watchtower 每 2 小时轮询，会自动跟踪 latest。
- **`v1.0.1`（2026-11-23）**：UI 交互修正版。代码随 `v1.0.1` 标签发布：复制按钮失败回退与提示、iOS 禁止输入框聚焦自动放大、消息流改为最新在下的聊天式布局、排序与批量控件移到输入框上方、移除移动端底部导航栏、标签数量改为不撑布局的角标。GHCR 镜像（`ghcr.io/mufeng510/private-drop`）发布时 `1.0.1` / `1.0` / `sha-6f67764` / `latest` 指向同一 manifest（version id 1619871453）；发布提交 `6f67764`。之后仅文档的 main 推送（如 `f4d6815`）会让 `latest` 跟进新 manifest，版本标签仍固定在 `6f67764` 的镜像上。GitHub Release：https://github.com/mufeng510/Private-Drop/releases/tag/v1.0.1 。两次 CI（main 45179757906、tag 45179803393）均 success，含真实后端 E2E 与 GHCR 推送。发布前本机实测：`go vet` / `go test ./...` / `go build ./...`、typecheck / lint / 25 单测 / build / mock E2E 17 / 真实后端 E2E 3 全通过。Watchtower 会自动拉取 `latest`。
- **`v1.0.2`（2026-11-23）**：消息流末标记与多选按钮微调。聊天布局下「— 没有更早的消息了 —」（新增 `messages.noOlder`，中英双语）从底部移到顶部，与加载更多/加载动画同区；多选模式由大号文字按钮改为 36px 图标切换钮，手机上与排序按钮同行，`lg` 起展开文字且高度恒为 36px；排序按钮内边距略收窄。E2E 增至 19 条（新增末标记位置与多选按钮尺寸断言）。代码随标签 `v1.0.2` 发布，GHCR `1.0.2` / `1.0` 指向该版本镜像，`latest` 随 main 推送更新。发布前本机实测：`go vet` / `go test ./...` / `go build ./...`、typecheck / lint / 25 单测 / build / mock E2E 19 全通过。
- 公网限制已按官方文档（2026）核实：Free/Pro 单请求 100 MB、Business 200 MB、Enterprise 自助最高 5 GB；分片上传仅绕过应用层限制，代理层限制与超时仍在（见 `docs/CLOUDFLARE.md`）。
- **`v1.1.0`（2026-11-30）**：登录流程简化 + 管理界面门禁加固。登录改为只需密码（不再要求 TOTP、不再设备审批/白名单），任何设备凭密码即可登录；TOTP/Passkey 仅用于进入管理界面的二次验证。修复由此暴露的绕过：因子注册/替换与日志/审计/存储/系统接口改为 `wrapMFA`，bootstrap 令牌仍允许首次配置。无数据库迁移，旧 `device_policy` 键保留但不生效。本机实测：`gofmt`/`go vet`/`go test ./...`/`go build`、前端 typecheck/lint/25 单测/build/mock E2E 19、真实后端 E2E 3（全新数据目录）全通过。发布提交 `a9c6ee5`，CI main run 46367804582 与 tag run 46367804303 均 success（含真实后端 E2E 与 GHCR 推送）；GHCR 版本 id 1661988256 上 `latest` / `1.1.0` / `1.1` / `sha-a9c6ee5` 指向同一 manifest；GitHub Release：https://github.com/mufeng510/Private-Drop/releases/tag/v1.1.0 。NAS 的 Watchtower 每 2 小时轮询，会自动跟进 `latest`。

## 12. 当前进度（审计后补全完成，2026-11-19 第二轮）
- 首轮 0～6 阶段已交付；针对任务书逐节审计发现的缺口已完成第二轮补全，详见 `docs/TEST_REPORT.md`。
- 第二轮新增：上传与消息绑定及删除/过期取消、附件 WS 同步、链接预览持久化、服务端上传并发限制、附件标签与文件批量接口、真实磁盘警戒与建议、keyset 分页、编辑保留期限、僵死上传清理与 needs_source、持久化 WS 事件日志、ZIP 原始目录、批量恢复模式、通知开关生效、resetpwd 审计、上传字节字段；前端搜索/文件/回收站批量操作、PWA 文件分享、标签图标排序、自动定位最新、并发设置恢复、Esc 退出、登录有效期、Playwright E2E、ESLint。
- GitHub Actions 首次真实运行（run 44508779998）：Backend / Frontend / Security scan / Docker build / Publish to GHCR 全部成功；GHCR 已发布 `latest` 与 `sha-859896f`。
- 任务列表已清空并重建为 4 条补全任务（plan 95d48f9e…）。
- 计划与 7 条阶段任务已录入 OpenChamber 项目知识（plan + todos）。
- 已验证（本机实测，非推断）：
  - `gofmt -l .`（无输出）、`go vet ./...`、`go build ./...`、`go test -count=1 ./...`（全部通过）。
  - `npm run typecheck`（0 错误）、`npm test -- --run`（4 文件 / 23 测试通过）、`npm run build`（PWA 产物生成）。
  - `docker build -t private-drop:verify .`（三阶段镜像构建成功）；`docker compose up -d` 容器 healthy。
  - 真实 E2E（本地二进制 + Docker 容器两轮）：初始化/防重复初始化、登录、MFA 门禁、设置读写、消息 CRUD/编辑/收藏/置顶、分片上传+合并+SHA-256 去重复用、鉴权下载（字节一致，未登录 401）、回收站与恢复、SPA 回退、11 个读接口 200、未登录访问 401。
  - 真实浏览器（Playwright + 系统 Chrome，连接 Docker 服务）验证：登录页、消息流、管理界面、保存期限值 45、通知开关状态、存储统计真实数字、系统诊断、0 条 console error。
  - MFA 门禁修复复测（2026-11-21，本机实测）：`go test ./...`、`go vet ./...`、`npm run typecheck`、`npm run lint`、`npm run build` 全通过；`npm test -- --run` 25 测试通过；mock E2E 12 通过（含新增"陈旧 MFA 令牌显示门禁 / 403 回退到门禁"2 条）；真实后端 E2E 3 通过（passkey + 双设备实时 + TOTP，全新数据目录）。新增后端测试 `TestMeReportsMFAValidity`。
  - **前端交互修正（2026-11-23，本机实测）**：
    - 复制按钮：新增 `web/src/lib/clipboard.ts`，优先用异步 Clipboard API，非安全上下文或失败时回退隐藏 textarea + `execCommand('copy')`；成功/失败都 toast（此前失败被静默吞掉，表现为"点了没反应"）。
    - iOS 输入框聚焦自动放大：`index.html` viewport 增加 `maximum-scale=1.0, user-scalable=no`（保留 `viewport-fit=cover`）；iOS 10+ 仍允许用户手动捏合缩放。
    - 消息流改为聊天式布局：仍按 `newest` 拉取最近 30 条（保证首屏是最新消息），在 `MessageStream` 的展示层反转数组，使最早在上、最新在下；"加载更多"哨兵移到顶部，`MessagesPage` 用 `overflow-anchor: none` + 高度差补偿手动锚定滚动位置，避免加载更早消息时跳动。排序 / 多选控制条与批量操作条从顶部移到消息流底部、输入框上方（新增 `chatLayout`、`controlsAtBottom` 两个 props，其他页面默认行为不变）。
    - 移除移动底部导航栏：删除 `BottomNav.tsx`、`nav.ts` 的 `bottomNav`、各页 `h-16 md:hidden` 占位；移动端改用顶栏汉堡按钮打开侧边菜单；输入框容器底部内边距改为 `env(safe-area-inset-bottom)`。
    - 验证：`npm run typecheck`、`npm run lint`、`npm test -- --run`（25 通过）、`npm run build`、`npm run test:e2e`（16 通过，含新增 `web/e2e/ui-changes.spec.ts` 的 4 条）；系统 Chrome 截图核对桌面 / 移动布局与 viewport meta。Docker 构建会重新生成 `web/dist`，源码改动可随镜像发布。
    - 标签数量徽标布局修复（2026-11-23）：`TagPicker` 的 compact 按钮原来把数量 span 内联在图标后面，而 Tailwind Preflight 把 `<svg>` 设为 `display:block`，导致数量换行到图标下方、按钮被撑高，整排操作按钮错位。改为按钮自身 `relative inline-flex size-9`、数量用 `absolute -right-1 -top-1` 角标（不影响布局），所有操作按钮恢复统一 36px 方块。E2E 断言标签按钮与复制按钮尺寸一致。
    - 复验（含标签修复）：typecheck / lint / 25 单测 / build / E2E 17 通过（新增 1 条标签布局回归），系统 Chrome 截图确认修复前后差异。
    - 消息流末标记与多选按钮优化（2026-11-23，本机实测）：聊天式布局下「— 没有更早的消息了 —」从消息流底部移到顶部（紧邻消息列表之前、置顶区之后），与「加载更多」哨兵同侧；文案新增 `messages.noOlder`（中英双语，i18n 键值一致性由测试保证）。多选模式由带文字的大号次要按钮改为 36px 方块图标切换钮，与大屏显示文字（`lg` 起展开，高度始终 36px）；排序按钮内边距略收窄，使两者在手机同一行显示。E2E 增至 19 条（新增末标记位置与多选按钮尺寸断言），typecheck / lint / 25 单测 / build 全通过，截图核对桌面与移动布局。

- **登录验证简化（2026-11-30，本机实测）**：按用户确认的范围，登录改为密码单因子（无 TOTP、无设备审批），TOTP/Passkey 仅保留管理界面门禁。后端删除 `Login` 的 TOTP/审批分支、`RegisterDevice` 的 policy 参数；前端删除登录页 TOTP 与审批 UI、初始化向导设备策略、管理界面待审批卡片。新增后端测试 `TestNewDevicesAreAutomaticallyAuthorized`、`TestLoginSucceedsWithoutTOTPCodeWhenTOTPEnabled`，并让真实后端 E2E 的 TOTP 用例改为断言「密码登录直达应用 + 管理界面仍要求 TOTP」。本机实测全部通过：`gofmt -l .`（无输出）、`go vet ./...`、`go test -count=1 ./...`、`go build ./...`；`npm run typecheck`、`npm run lint`、`npm test -- --run`（25 通过）、`npm run build`、`npm run test:e2e`（19 通过）、`npm run test:e2e:real`（3 通过，全新数据目录 + 本地真实后端）。文档已同步：`docs/API_CONTRACT.md`、`docs/SECURITY.md`、`docs/CONFIGURATION.md`、README 中英、`INSTALL`/`PUBLIC_DEPLOY`/`CLOUDFLARE`/`TESTING`；`TEST_REPORT.md` 与 `FINAL_REPORT.md` 保留历史记录并加变更提示。
- **只读审查后的安全加固（2026-11-30，本机实测）**：审查发现密码单因子登录使「写二次因子 / 读管理数据」端点暴露，已把 `totp/setup|enable`、`passkey/register/begin|finish`、`logs/audit/storage/system` 改为 `wrapMFA`，新增 `TestAdminActionsRequireMFAAfterPasswordOnlyLogin` 回归测试；真实 E2E 用例同步刷新因子注册后签发的 MFA 令牌。复验全部通过：`gofmt -l .`（无输出）、`go vet ./...`、`go test -count=1 ./...`、`go build ./...`、`npm run typecheck`/`lint`/`test -- --run`（25）/`build`、`npm run test:e2e:real`（3，全新数据目录）。`npm run test:e2e`（mock 19）在加固前已通过，加固未改前端业务代码，仅调整真实后端 E2E 用例。

## 13. 已知问题 / 未验证项
- **设备撤销的自然后果（2026-11-30 登录简化后）**：新设备一律自动授权，且 `RegisterDevice` 只匹配 `revoked_at IS NULL` 的设备；因此被撤销的设备若再次输入正确密码，会作为"新设备"重新获得授权。这是"凭密码即可登录"设计的固有取舍（此前 `device_policy=open` 时同样如此）。若需要永久封禁某个设备标识，需后续单独实现"按 clientKey 拒绝"。
- 已按只读安全审查修复：设备身份改用客户端生成的 `X-Device-Key`（名称不再作为身份，防止审批绕过）；撤销设备立即断开其 WebSocket；MFA 令牌按设备绑定并在登出/注册二次因子时撤销；设备管理接口加 MFA 门禁（一次性码审批除外）；初始化在事务内二次检查，消除并发抢注 TOCTOU。
- 第二轮仍未验证：Passkey 真实验证器、TOTP 浏览器完整启用、双浏览器实时同步、真实 Tunnel 环境 LAN 判定、链接解析对真实站点抓取与 DNS 重绑定。
- Passkey/WebAuthn 已实现并通过编译，但未使用真实验证器（硬件密钥/平台验证器）做端到端联调；TOTP 已实现但未在浏览器中走通完整启用流程。
- WS 历史补齐使用进程内环形缓冲，服务重启后缓冲丢失；限流状态亦为进程内（单实例自用场景可接受）。
- 缩略图仅支持图片；视频返回 `THUMBNAIL_UNAVAILABLE` 由前端回退；Office 文件仅下载不在线转换。
- 链接解析的 SSRF 拦截有单元测试，但未对真实外部站点抓取做集成测试。
- GitHub Actions / GHCR 发布流水线已配置但未在 GitHub 上实际运行；本地仅做了 `docker compose config` 与 `docker build --check`。
- 手机系统分享的文件 multipart 接收依赖浏览器/SW 能力，iOS/后台上传限制见 `docs/KNOWN_LIMITATIONS.md`。
- 应用内无备份功能，依赖 NAS 备份整个 `data/`（见 `docs/BACKUP_RESTORE.md`）。

## 14. 重要决策
- 采用 Go 单二进制 + SQLite（纯 Go 驱动 `modernc.org/sqlite`）以满足单容器、低资源、易备份。
- 前端构建产物通过根目录 `embed_assets.go` 嵌入 Go 二进制（go:embed 不支持 `..`，故该文件必须在仓库根）。
- **设置键适配**：后端以 snake_case 字符串存储（大小为字节），前端以 camelCase 强类型使用（大小为 MB）；在 `web/src/api/settings.ts` 做双向翻译，避免改动任一侧契约。PATCH 后重新读取设置以对齐响应（后端只返回 changed 列表）。
- **MFA 自举**：首次初始化/无二次因子时的登录会下发 24h 的 bootstrap MFA 令牌（`IssueBootstrapMFA`），否则无法进入管理界面配置 TOTP/Passkey；注册二次因子后不再下发。
- **响应形状适配**：`/api/recycle` 返回 `{messages,files}`，前端适配为 `{items}`；`/api/storage/stats` 后端补齐前端所需指标；`/api/system/diagnose` 前端将扁平检查表归一化。
- **Docker 权限**：绑定挂载常由 Docker 建为 root 所有，入口脚本在必要时修复属主后降到非 root，解决首次部署启动失败。
- **初始化 fail-closed**：带代理头（`X-Forwarded-For` / `CF-Connecting-IP` / `X-Real-IP`）且直接对端不在 `TRUSTED_PROXY_CIDRS` 的初始化请求一律 403，防止公网经 Tunnel 被误判为局域网而抢先初始化；仅有受信任代理时才用 XFF 判定真实 IP。
- 业务包通过 `events.Sink` 接口发事件，避免 ws/api 循环依赖。
- **MFA 门禁以服务端为准（2026-11-21 修复）**：前端不能仅凭 localStorage 里存在 `mfaToken` 就判定管理界面已解锁——该令牌 10 分钟过期，且登出/注册二次因子时服务端会撤销。`GET /api/auth/me` 增加 `mfaValid` 字段（校验请求携带的 MFA 令牌），前端 `setMe` 据此同步 `adminUnlocked` 并清除失效令牌；API 客户端收到 403 `MFA_REQUIRED` 时通过 `session.invalidateMfa()` 回调把界面打回验证门禁，且抑制误导性的 "secondary verification required" toast。注册 Passkey 后需用新断言 `mfaVerify` 重新换取令牌（服务端注册因子时会撤销旧令牌），与 TOTP 启用流程保持一致。
- **登录验证简化（2026-11-30，用户明确选择「TOTP + 设备审批都去掉」）**：`Login` 删除 TOTP 校验与审批分支，密码正确即签发会话；`RegisterDevice` 去掉 policy 参数，新设备一律 `authorized=1`，不再写 `device_requests`、不发审批事件/通知；`device_policy` 从 `mutableSettings` 移除，旧 DB 键保留但不生效（未写迁移）。请求体中的旧 `totp` / `policy` 字段仍被忽略，兼容旧客户端。bootstrap MFA 逻辑保留：尚未设置二次因子时仍下发 24h 管理令牌，避免无法进入管理界面配置 TOTP/Passkey。审批相关 API 与 `LoginWithDevice` 保留兼容但前端不再暴露。教训：安全策略收紧/放宽都要先和用户确认范围，`TOTP at login` 与 `设备审批` 是两个独立机制，用户说的「二次验证」可能同时指两者。
- **登录改密码单因子后必须收紧的边界（2026-11-30 只读审查发现并修复）**：原先 `totp/setup|enable`、`passkey/register/begin|finish` 与日志/审计/存储/系统端点只有 `withAuth`。改动前密码单拿不到会话，改动后可用密码登录→替换 TOTP/注册自己的 Passkey→自行 `mfaVerify` 签发管理令牌，绕过门禁。已把这些端点改为 `wrapMFA`（bootstrap 令牌也能通过，首次注册不受影响）；`/api/auth/mfa/verify` 保持 auth-only。`completion_test.go` 的存储统计用例随之改用带 MFA 头的请求。教训：放宽登录因子时，必须同步盘点所有「写安全配置/读管理数据」的端点，它们的保护原先隐含依赖登录侧的二次验证。
