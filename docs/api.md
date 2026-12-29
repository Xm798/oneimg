# API 指南

API 基础路径为 `/api/v1`。外部客户端使用个人访问令牌（PAT），不要复用旧版全局 API Token，也不要把管理员密码写入集成脚本。

## 创建个人访问令牌

1. 在浏览器登录，先完成初始改密或账号恢复。
2. 打开“账户设置 → API 令牌”，创建命名明确的令牌。
3. 按用途选择最小 scope 和有效期：30、90、365 天或永不过期。
4. 创建后立即安全保存明文，界面与创建接口仅显示一次。

下面的列表和上传示例使用同一枚 PAT，因此需要同时勾选 **`images:read` 和 `images:write`**。仅查看列表时只需 `images:read`；上传、读取上传选项或 URL 导入必须有 `images:write`，只读令牌不能用于上传。

PAT 使用 `Authorization: Bearer <token>` 请求头，不放在 URL、截图、公开日志或源码中。scope 只是令牌上限，实际操作仍受所属用户当前角色、功能权限、存储桶授权和资源所有权约束。用户降权、删除及凭证撤销会影响已有令牌。

### 权限范围

| scope | 用途 |
| --- | --- |
| `images:read` | 查询媒体列表和详情 |
| `images:write` | 上传、URL 导入、读取上传选项、修改文件标签 |
| `images:delete` | 删除媒体 |
| `tags:read` / `tags:write` | 查询 / 管理标签 |
| `storage:read` / `storage:write` | 查询 / 管理存储桶、连接测试 |
| `users:read` / `users:write` | 查询 / 管理用户 |
| `settings:read` / `settings:write` | 查询 / 修改系统设置 |
| `stats:read` | 读取统计 |

例如已有存储连接测试除了 `storage:write`，还要求用户具备 `storage:update` 权限；scope 不能绕过这一检查。

## 常见请求

以下命令使用 Bash。将地址换成自己的部署，通过交互读取 PAT，避免将明文写入命令历史；不会在本地保存令牌文件：

```bash
ONEIMG_URL='https://oneimg.example.com'
read -r -s -p 'PAT: ' ONEIMG_TOKEN
printf '\n'
```

### 查询列表与上传限制

```bash
curl -sS --get "${ONEIMG_URL}/api/v1/images" \
  -H "Authorization: Bearer ${ONEIMG_TOKEN}" \
  --data-urlencode 'page=1' \
  --data-urlencode 'page_size=20' \
  --data-urlencode 'media_type=image'

curl -sS "${ONEIMG_URL}/api/v1/upload-options" \
  -H "Authorization: Bearer ${ONEIMG_TOKEN}"
```

列表可用 `media_type=image|video` 筛选，不传则返回全部。还支持 `q`、`bucket_id`、逗号分隔的 `tag_ids`、`untagged`、`sort` 和 `order`；`uploader_role` 仅供管理员筛选。页码从 1 开始，`page_size` 默认 20、最大 100。

`upload-options` 返回当前允许的 MIME 类型、图片 / 视频分类大小上限、每批数量及可用存储桶。`allowed_types` 设置项只配置图片类型，视频是否可用由 `video_upload_enabled` 决定。

`GET /api/v1/image-storages`（需要 `images:read`）返回当前用户可见媒体实际所在的存储 `id`、`name`、`type` 和 `disabled`，管理员包含全部媒体。已停用、容量已满或无上传权限的存储同样返回，适合显示存储名称和填充 `bucket_id` 筛选；选择上传目标仍应使用 `upload-options`。

S3/R2 存储的直链域名是存储配置的 `config.public_domain`。`PATCH /api/v1/storage-buckets/{id}` 的 `config` 只需包含要修改的字段，但 `name`、`type`、`capacity_bytes` 须一并提交当前值，省略 `capacity_bytes` 会把容量改为无限。只改域名不需要重新提供凭证，传空字符串表示改回经 OneImg 访问；格式错误或用于其他存储类型时返回 `422`，`errors[].field` 为 `config.public_domain`。系统设置已不再接受 `public_image_domain`，见[升级指南](upgrading.md#升级至-v430-的直链域名)。

`PATCH /api/v1/settings` 只需包含要修改的字段，所有字段在一个事务中保存：任一字段无效时全部不保存，返回 `422`，`errors[].field` 是出错的字段名（与请求体一致，如 `main_image_quality`），`errors[].code` 一般为 `invalid`，默认存储已停用时为 `storage_disabled`。成功时返回本次修改涉及的分组的全部字段，`groups` 列出这些分组；要读取其他分组，使用 `GET /api/v1/settings`。

`GET /api/v1/tags`（需要 `tags:read`）返回全部标签的 `id`、`name` 和 `count`。`count` 是标签在当前用户可见文件中的使用次数：管理员统计全部文件，普通用户只统计自己的文件，未使用的标签为 0。

### 搜索与排序

`GET /api/v1/images?q=...` 搜索文件名、原始文件名、原始 URL 和内容哈希；`GET /api/v1/users?username=...` 搜索用户名。两种数据库均先去除查询首尾空白，再用 `NFC(UnicodeCaseFold(NFC(value)))` 做包含匹配：

- `STRASSE` 可匹配 `Straße`，`Σ` 可匹配 `σ` 和 `ς`。
- 组合形式与预组合形式的重音字符一致，但 `e` 与 `é`、半角与全角不合并。
- `%` 匹配任意长度，`_` 匹配归一化后的一个字符；反斜杠是字面值，不是转义符。
- 搜索字段仅内部使用，不出现在响应；展示原文、用户名登录 / 唯一约束、Passkey 名称规则和媒体原始路径保持既有语义。

图库排序 `sort` 允许 `created_at`、`file_size`、`filename`、`id`，`order` 为 `ASC` / `DESC`；无效参数返回查询参数错误。每种排序追加同方向 ID 次排序，静态数据中相同时间、大小、文件名的翻页顺序稳定。文件名按二进制顺序；时间按实际时刻，空时间在升序最前、降序最后。分页过程中有新增或删除时，页码分页仍可能发生位置变化。用户列表按 `username` 排序同样使用二进制顺序，不随 PostgreSQL 数据库的区域设置变化。

统计接口 `GET /api/v1/stats/dashboard` 和 `GET /api/v1/stats/images` 查询数据库失败时返回 HTTP `500`、问题代码 `stats_read_failed`。时间桶按应用时区划分。

存储请求 `capacity_bytes` 允许 `0` 到 `9223372036854775807`，`0` 表示无限容量；超过上限返回 `422` 容量校验错误。文件字节数和计量同受非负 `int64` 上限约束，无限容量仍不能突破数值上限。

### 上传图片或视频

先确认 PAT 有 `images:write`，并将本地文件名替换为实际存在的文件：

```bash
curl -sS -X POST "${ONEIMG_URL}/api/v1/images" \
  -H "Authorization: Bearer ${ONEIMG_TOKEN}" \
  -F 'images=@photo.jpg' \
  -F 'images=@second-photo.webp'
```

每批最多 10 个文件，重复使用 multipart `images` 字段；可用 `-F 'bucket_id=1'` 指定有权使用的桶。需要标签时，先创建或查询现有标签，再重复传入 `-F 'tag_ids=2' -F 'tag_ids=3'`；包含不存在的标签 ID 时，整批请求返回 `422`。

启用视频后，同一接口和 `images` 字段也接受 MP4 / WebM，例如 `-F 'images=@clip.mp4'`。没有单独的 `/videos` 接口。视频大小与兼容性规则见[使用指南](usage.md#视频上传与播放)。

**批量上传返回 HTTP 200 也可能包含文件失败。** 必须检查 `data.files` 中每项的 `success`、`error`，以及 `data.summary` 的 `total`、`succeeded`、`failed`；`duplicate` 表示复用已有记录，成功项通过 `image` 返回媒体信息。

### 从 URL 导入图片

此接口要求 `images:write`，仅接受允许访问的 HTTP / HTTPS 图片 URL，不用于导入视频：

```bash
curl -sS -X POST "${ONEIMG_URL}/api/v1/image-imports" \
  -H "Authorization: Bearer ${ONEIMG_TOKEN}" \
  -H 'Content-Type: application/json' \
  -d '{"url":"https://images.example.com/photo.jpg"}'
```

示例域名需要替换为实际图片来源。服务端先检查 URL、目标存储和标签，再下载远端图片；下载不占用图像处理槽。导入专有的错误：

| 状态与代码 | 含义与处理 |
| --- | --- |
| `403` `remote_address_forbidden` | URL 或其解析结果指向内网、保留或特殊用途地址，改用公网地址 |
| `422` `invalid_import_url` / `remote_image_too_large` / `remote_content_not_image` | URL 无效、超过单文件大小限制或内容不是图片，重试不会成功 |
| `429` `import_concurrency_exceeded` | 同一用户最多同时进行 2 个导入；等待当前导入完成或按 `Retry-After` 重试 |
| `503` `import_busy` | 全站导入容量已满，按 `Retry-After` 重试 |
| `503` `image_processing_busy` | 下载完成但图像处理繁忙，按 `Retry-After` 重试 |
| `504` `remote_image_too_slow` | 远端停滞超过 10 秒、速度过低或 60 秒内无法完成 |
| `502` `remote_image_download_failed` | 远端返回错误状态、连接失败或 DNS 解析失败 |

完成调用后可清除当前 Shell 中的令牌变量：

```bash
unset ONEIMG_TOKEN
```

## 响应与错误处理

大多数成功响应以 `data` 包装结果；分页列表另有 `meta.pagination`，包含 `page`、`page_size`、`total`、`total_pages`。删除、撤销等接口可能返回 `204` 且无正文。

请求级错误使用 `application/problem+json`。例如错误的媒体类型筛选：

```json
{
  "type": "urn:oneimg:problem:invalid_query_parameter",
  "title": "Unprocessable Entity",
  "status": 422,
  "detail": "media_type 只能是 image 或 video",
  "code": "invalid_query_parameter",
  "instance": "/api/v1/images",
  "request_id": "example-request-id"
}
```

部分校验错误还提供 `errors` 字段，列出 `field`、`code`、`message`。排查时保留 `request_id` 或响应头 `X-Request-ID`，但去掉密码、完整认证头和存储凭据。

下表按状态码列出全部错误代码。批量上传中单个文件的失败使用相同代码，但整体仍返回 `200`；URL 导入专有的代码见[从 URL 导入图片](#从-url-导入图片)。

| 状态与代码 | 含义与处理 |
| --- | --- |
| `400` `malformed_json` / `malformed_multipart` / `invalid_id` | 请求体或路径中的 ID 格式错误，修正请求 |
| `400` `passkey_registration_expired` | Passkey 注册已过期，重新开始注册 |
| `401` `authentication_required` / `invalid_session` / `invalid_bearer_token` | 未登录，或会话、令牌无效、过期或已撤销；重新登录或创建新 PAT，不循环重放旧凭据 |
| `401` `invalid_credentials` / `current_password_invalid` / `passkey_login_failed` | 用户名、密码或 Passkey 验证未通过 |
| `403` `insufficient_scope` / `permission_denied` / `storage_access_denied` | 令牌缺少 scope，或用户缺少功能权限、存储桶授权 |
| `403` `image_access_denied` / `image_delete_denied` / `image_tag_denied` | 无权查看、删除该文件或修改其标签 |
| `403` `session_required` / `csrf_validation_failed` / `origin_not_allowed` | 接口只接受浏览器会话，或 CSRF、请求来源校验未通过 |
| `403` `password_change_required` / `invalid_bootstrap_code` | 先在浏览器完成改密 / 恢复，或核对本地恢复码 |
| `403` `registration_disabled` / `invalid_account_role` / `username_change_forbidden` | 注册未开放、账户角色无效，或普通用户不能修改用户名 |
| `403` `user_not_manageable` / `permission_not_held` | 目标管理员的权限不少于自己，或要授予自己没有的权限；需由权限更多的管理员操作 |
| `403` `protected_user` / `default_storage_protected` | 超级管理员、当前登录用户或内置本地存储受保护，不能这样操作 |
| `404` `api_not_found` / `resource_not_found` / `image_not_found` / `tag_not_found` / `storage_not_found` / `user_not_found` / `token_not_found` / `passkey_not_found` / `avatar_not_found` | 路径或目标不存在，或已被删除、撤销 |
| `405` `method_not_allowed` | 接口不支持该 HTTP 方法 |
| `409` `concurrent_update_conflict` | 用户数据或要删除的图片被并发修改，请求未生效；重新读取后重试 |
| `409` `storage_config_changed` | 上传期间存储配置被修改或存储桶被删除，文件未保存；确认目标存储后重新上传 |
| `409` `storage_capacity_exceeded` | 存储桶容量不足，文件未保存；清理文件、提高容量或改用其他存储，直接重试不会成功 |
| `409` `storage_object_conflict` | 对象名称冲突，文件未保存；可重试，反复出现时核对存储，不使用覆盖写绕过 |
| `409` `storage_disabled` / `storage_is_upload_default` | 目标存储已停用，或操作的是当前默认存储；改用其他存储或先调整设置，重试不会成功 |
| `409` `storage_purge_interrupted` | 清理远端文件期间存储被启用或更换了位置，清理已停止；核对存储后再次删除会继续清理剩余部分 |
| `409` `storage_purge_incomplete` | 有图片的文件位置无法确定，已跳过；`purge.unresolvable_images` 为保留的记录数。直接重试不会成功，先[修正路径](upgrading.md#修正无法确定的文件位置)，或改用 `purge_objects=false` |
| `409` `storage_object_unresolvable` | 无法确定要删除的图片的文件位置，或另一条记录可能使用同一文件，文件和记录已保留。直接重试不会成功，先按服务器日志中的图片 ID [修正路径或存储配置](upgrading.md#修正无法确定的文件位置) |
| `409` `username_conflict` / `tag_name_conflict` / `storage_name_conflict` / `passkey_name_conflict` | 名称已被使用，换一个名称 |
| `409` `passkey_conflict` / `passkey_limit_reached` | Passkey 已注册，或已达到每个账户 10 个的上限 |
| `413` `request_too_large` / `upload_batch_too_large` / `file_too_large` | 请求体、上传批次或头像过大；批量上传中的单个文件超限也使用 `file_too_large` |
| `415` `unsupported_media_type` | `Content-Type` 与接口要求不符 |
| `422` `validation_error` / `invalid_query_parameter` / `too_many_files` | 字段或查询参数无效，或每批超过 10 个文件；按 `errors` 和 `detail` 修正 |
| `422` `unsupported_image_format` / `image_dimensions_exceeded` / `image_metadata_unreadable` | 格式不支持（包括 SVG）、尺寸超限，或无法移除元数据；最后一种情况重新导出图片后再上传，其余重试不会成功 |
| `422` `credentials_required_for_new_endpoint` | 更换存储端点或账户时必须同时提供新凭证 |
| `422` `storage_disabled` | 不能把已停用的存储设为默认存储 |
| `422` `passkey_registration_failed` | Passkey 注册验证未通过；同一代码也用于读取失败时的 `500` |
| `429` `rate_limit_exceeded` | 遵循 `Retry-After` 等待，减少调用频率 |
| `500` 以 `_failed` 结尾的代码，以及 `internal_error` / `settings_unavailable` | 服务器或数据库故障；按 `request_id` 查看服务器日志，写请求先核对结果再重试 |
| `501` `random_images_not_implemented` | 随机图片接口尚未提供 |
| `502` `storage_connection_failed` / `storage_delete_failed` / `file_upload_failed` | 存储拒绝或无法完成操作，原因记录在服务器日志；删除失败可重试，上传失败先核对图库再重试 |
| `503` `image_processing_busy` | 稍后重试失败项；请求级响应带 `Retry-After`，不要无限自动重试 |
| `503` `config_secret_required` | 服务器未配置 `CONFIG_SECRET`，不能创建 PAT 或读写存储凭据；**不要重试**，由部署者[补上配置](upgrading.md#升级至-v500-的密钥与凭据) |
| `503` `passkey_unavailable` | Passkey 配置无效而未启用，由部署者检查[配置](deployment.md#passkey)，重试不会成功 |
| `504` `storage_connection_timeout` | 存储连接测试超时，检查端点与网络，按 `Retry-After` 重试 |
| `504` `storage_delete_timeout` | 删除存储桶超时；已完成的部分已保存，再次提交同一删除请求即可继续 |

密码修改或管理员重置会撤销该用户全部旧会话和 PAT；管理员重置还会撤销其 Passkey，并要求首次登录改密。普通升级不会无条件清空正常历史 PAT；v4.1.3 的历史默认密码风险账号是例外。具体规则见[升级指南](upgrading.md#初始化与账号恢复)。

## 浏览器认证与完整契约

项目网页使用 Session Cookie，写请求还需匹配的 `X-OneImg-CSRF`；外部集成优先使用 PAT，无需自行模拟网页登录。令牌管理和头像上传 / 移除仅接受浏览器会话，不能使用现有 PAT 创建另一枚 PAT。修改密码、注册或撤销 Passkey 等敏感操作还需当前密码，并共享每用户 5 分钟 5 次的密码校验限流。同一用户名短时间内多次密码错误后，登录接口的响应会延迟，最长约 5 秒；客户端超时应大于该值。

在自己的部署中访问以下地址，将 `https://oneimg.example.com` 换成实际 Origin：

| 入口 | 地址 |
| --- | --- |
| OpenAPI YAML | `https://oneimg.example.com/api/openapi.yaml` |
| OpenAPI JSON | `https://oneimg.example.com/api/openapi.json` |
| Swagger UI | `https://oneimg.example.com/api/docs` |

仓库契约源文件为 [api/openapi.yaml](../api/openapi.yaml)。Swagger UI 从 jsDelivr 加载固定版本并校验完整性；CDN 不可达时页面为空白，可直接读取 YAML / JSON 契约。在 Swagger UI 中填写的令牌只保存在当前页面，刷新后需重新填写。新增接口或生成客户端的维护方式见[开发指南](development.md#接口契约与客户端生成)。
