# dbx-plugin-qiniu

在 [DBX](https://github.com/t8y2/dbx) 中操作七牛云 Kodo 对象存储的插件：提供七牛连接，并把对象、链接、空间与 CDN 操作以 MCP/AI 工具的形式暴露给 DBX 内置 AI 助手和外部 MCP 客户端。

## 功能

- **文件管理页**：连接提供方绑定 `filesystem_provider`，在 DBX 中打开七牛连接即进入 DBX 内置文件管理器：按目录浏览空间与对象（目录分组 + 分页），预览文本与图片（单文件预览上限 4 MiB）。后端完整实现了 `filesystem/list|read|write|createDirectory|delete|rename`，只读连接会拒绝所有修改操作。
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

工具通过 DBX MCP 服务器暴露为 `dbx_qiniu__<工具名>`；凭据由宿主从保存的连接生成并注入，不会经过模型或 MCP 客户端。只读连接会拒绝所有 write / full 工具。

## 本地开发

```bash
cd backend
go test ./...
go build -o ../bin/dbx-plugin-qiniu .
```

要求 Go 1.22+。后端只依赖 DBX 插件 SDK 与七牛官方 Go SDK。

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

无需启动 DBX 即可联调前后端。

## 限制

- DBX 内置文件管理器目前只提供目录导航、分页和预览，没有上传、下载、删除、重命名的界面按钮；这些操作暂时通过 MCP 工具完成（上传、下载到本地、删除、复制、移动都有对应工具）。
- 上传使用表单上传，单文件上限 512 MiB；内联内容上限 16 MiB。
- 单次 MCP 调用超时 55 秒，大文件请通过 S3 Browser 等图形界面插件上传。
- `get_object` 默认返回文本预览（最多 64 KiB），二进制内容只返回前 64 字节的十六进制。

## License

[Apache-2.0](LICENSE)
