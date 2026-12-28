# dbx-plugin-qiniu

在 [DBX](https://github.com/t8y2/dbx) 中操作七牛云 Kodo 对象存储的插件：提供七牛连接，并把对象、链接、空间与 CDN 操作以 MCP/AI 工具的形式暴露给 DBX 内置 AI 助手和外部 MCP 客户端。

## 功能

- **七牛工作台**：按目录浏览空间与对象（空间切换、面包屑、分页加载），文本与图片预览；**分块上传**（多选 + 拖拽文件夹，流式直传不落盘）、**分块下载**（宿主原生保存对话框）、新建文件夹、重命名/移动、删除（文件夹递归确认）、公开/私有链接分享；传输面板带进度与取消；工具栏一键跳转七牛云控制台对应空间。
- **域名映射**：空间与自定义域名可在工作台「🌐 域名映射」里按 `空间名=域名` 直接配置（保存在插件本地，优先级最高），也可在连接表单的 `domain_map` 字段配置；未配置时回退到绑定的域名（部分 IAM 密钥无权限查询域名列表，此时手动配置即可）。
- **DBX 通用文件管理器**：连接同时绑定 `filesystem_provider`，也可从 DBX 文件管理器浏览（预览上限 4 MiB）。
- **连接提供方**：AccessKey / SecretKey 连接七牛 Kodo，可选默认空间、存储区域（默认按空间自动探测）与访问域名，支持只读连接。
- **MCP 工具（14 个）**：

| 工具集 | 工具 | 权限 | 说明 |
| --- | --- | --- | --- |
| objects | `list_objects` | read | 列举对象，按 marker 分页 |
| objects | `stat_objects` | read | 批量查询对象元数据 |
| objects | `get_object` | read | 文本预览或下载到本地（返回 sha256） |
| objects | `upload_object` | write | 上传本地文件或内联文本 |
| objects | `fetch_url` | write | 让七牛从 URL 抓取文件 |
| objects | `copy_object` | write | 复制对象（可跨空间） |
| objects | `move_object` | write | 移动 / 重命名对象 |
| objects | `delete_objects` | full | 批量删除对象 |
| share | `sign_private_url` | read | 生成私有空间签名下载链接 |
| share | `build_image_url` | read | 生成 imageView2 图片处理链接 |
| bucket | `get_bucket_info` | read | 空间信息、域名与配额 |
| bucket | `list_buckets` | read | 列出可见空间 |
| cdn | `refresh_urls` | write | 刷新 CDN 缓存 |
| cdn | `prefetch_urls` | write | CDN 预取 |

工具通过 DBX MCP 服务器暴露为 `dbx_qiniu__<工具名>`；凭据由宿主从保存的连接生成并注入，不会经过模型或 MCP 客户端。只读连接会拒绝所有 write / full 工具与界面写操作。

## 本地开发

```bash
npm install
npm run build     # Svelte 工作台 -> ui/
npm test          # UI 库单元测试（node --test）
cd backend
go test ./...
go build -o ../bin/dbx-plugin-qiniu .
```

要求 Go 1.22+ 与 Node.js（构建 UI）。后端依赖 DBX 插件 SDK 与七牛官方 Go SDK。

### 打包与安装

```bash
npm install --global @dbx-app/plugin-cli
dbx-plugin package .
```

生成的 `dist/*.dbxp` 在 DBX「插件中心 → 设置 → 第三方与开发者选项」开启「允许安装未签名开发包」后安装。

### 调试

```bash
dbx-plugin dev --path . --port 5190
```

无需启动 DBX 即可联调前后端（`ui_watch` 构建成功后会输出 `DBX_UI_BUILD_SUCCESS` 触发页面重载）。

## License

[Apache-2.0](LICENSE)
