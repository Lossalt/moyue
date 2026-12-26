# 墨阅 (moyue) · fnOS FPK 打包

本目录是「墨阅」原生 fnOS 应用的 FPK 包源码。`build_fpk.sh` 编译 `../web` 的 Go 后端，并用 **fnpack 1.2.1** 打成 **x86、未签名** 的 FPK：

```
../dist/MoYue-fnos-1.0.0-x86.fpk
```

当前仅声明 x86 平台，不含 arm 包。

## 目录结构

```
fnos/
├── manifest                 # 应用元信息（appname=moyue、version=1.0.0、platform=x86…）
├── config/
│   ├── privilege            # 包用户/组 moyue，run-as=package
│   └── resource             # 数据共享 moyue/library，读写权限授予 moyue
├── app/
│   ├── ui/config            # 桌面入口 moyue.main（iframe，统一网关 /app/moyue）
│   ├── ui/images/           # 64/256 图标（入口配置引用）
│   └── bin/moyue            # 构建产物，不提交
├── cmd/                     # main + 9 个生命周期回调脚本
├── wizard/                  # 无向导步骤（保留空目录）
├── ICON.PNG / ICON_256.PNG  # 包管理器显示的 64/256 图标
├── build_fpk.sh             # 构建脚本
├── .gitignore               # 忽略 .tools/、app/bin/、var/、tmp/、*.fpk 等
└── README.md
```

## 构建

前置条件：

- Go 1.27.x。脚本默认使用 `../.gotool/go/bin/go`，找不到时使用工作区的 `.gotool/go/bin/go`，也可用 `GO_BIN=/path/to/go` 指定。
- `curl`、`tar`、`md5sum`。
- `../web` 下必须有可构建的 Go `main` 包（服务入口）；后端未就绪或编译失败时脚本会以非零退出。

```bash
cd ink-reader/fnos
./build_fpk.sh
```

脚本做的事：

1. 若 `.tools/fnpack` 不存在，从 `https://static2.fnnas.com/fnpack/fnpack-1.2.1-linux-amd64` 下载到本目录 `.tools/`（不写入系统目录）。
2. `cd ../web && CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags "-s -w" -o ../fnos/app/bin/moyue .`
3. `fnpack build --directory <本目录>`。fnpack 1.2.1 的 build 只有 `--directory`，默认即未签名；脚本只在检测到较新 fnpack 提供 `--nosign` 时才追加该参数。
4. 校验包内必需文件、`manifest` 中 `checksum = md5(app.tgz)`、`app.tgz` 中 `bin/moyue` 与 `ui/config`、两张入口图标。
5. 把生成的 `moyue.fpk` 复制为 `../dist/MoYue-fnos-1.0.0-x86.fpk`，并打印文件大小与 sha256。

`fnpack 1.2.1 --help` 自报版本为 `1.2.0`，这是上游二进制自带的信息；下载地址和文件名仍对应 1.2.1。

## 运行时约定

- 应用以包用户/组 `moyue` 运行（`config/privilege` 的 `run-as: package`），`cmd/main` 不执行任何 root 操作。
- 二进制：`${TRIM_APPDEST}/bin/moyue`；网关 socket：`${TRIM_APPDEST}/app.sock`。
- 数据：`${TRIM_PKGVAR}/data`；日志：`${TRIM_PKGVAR}/app.log`；PID：`${TRIM_PKGVAR}/app.pid`。
- 书库目录：`config/resource` 声明的数据共享 `moyue/library`。`cmd/main` 使用 `TRIM_DATA_SHARE_PATHS` 冒号分隔列表的第一项；未设置时回退到 `${TRIM_PKGVAR}/library`。
- 启动参数：`-socket <socket> -data <data> -library <library>`。
- `cmd/main start|stop|status`：
  - `status` 运行中退出 0，未运行退出 3；
  - `start` 幂等，后台启动并等待 socket 出现（最长 10 秒）；
  - `stop` 先发 SIGTERM，10 秒未退出再 SIGKILL，并清理 PID 与 socket；
  - 只停止属于本包二进制（`/proc/<pid>/exe` 或 cmdline 校验）的进程，不误杀复用 PID；
  - 失败时把错误写入 `${TRIM_TEMP_LOGFILE}`（若提供）并以非零退出。
- 卸载回调不删除书库数据；`moyue/library` 下的用户书籍会保留。

## 安装（未签名包，手动安装）

本包没有开发者签名（无 `META-INF/`），**不能上架应用商店**，只能本地/手动安装。官方 `--nosign` 说明即 "For local debugging only"。

方式一：fnOS 桌面 **应用中心 → 手动安装**，选择 `MoYue-fnos-1.0.0-x86.fpk`。

方式二（需要相应权限）：

```bash
appcenter-cli install-fpk /path/to/MoYue-fnos-1.0.0-x86.fpk
```

注意：

- 安装环境为 **x86_64**、fnOS **≥ 1.1.3100**。
- 未签名包在部分 fnOS 版本会提示「未经验证应用安全提示」等签名校验信息；请确认包来源可信后再手动继续。签名包/证书校验失败会提示「安装文件校验失败」或「无法校验安装文件」。
- 需要正式发布时，应使用开发者证书和较新的 fnpack（1.3.3+）重新签名打包；本脚本固定使用 1.2.1，不包含签名步骤。
- 已在 fnOS 1.2.1202 x86_64 上安装、启动、停止并运行验证；本包未签名，只能手动安装，不能上架应用商店。

## 验证状态（2026-12-27）

- `bash -n`：`build_fpk.sh` 与 `cmd/` 下全部脚本语法检查通过。
- 图标：`assets/icon_64.png` = 64×64、`assets/icon_256.png` = 256×256，已原样复制到包根与 `app/ui/images/`。
- 真实构建：`./build_fpk.sh` 使用 Go 工具链与 fnpack 1.2.1（下载逻辑也在临时仓库副本中验证）成功，产物 `../dist/MoYue-fnos-1.0.0-x86.fpk` 约 11 MB，sha256 `1a2a44611e6abc1c5d12ce434b57363c53d047fb640deb088c6e0e8982e4934b`（重新构建会变化，以脚本输出为准）。
- `tar -tzf` 检查通过：外层含 `manifest`、`app.tgz`、`config/privilege`、`config/resource`、`cmd/*`（9 个脚本）、`ICON.PNG`、`ICON_256.PNG`、`wizard/`；`app.tgz` 含 `bin/moyue`、`ui/config`、`ui/images/icon_64.png`、`ui/images/icon_256.png`、`config/privilege`、`config/resource`；前端资源由 Go `embed` 编入二进制。
- `manifest.checksum` 与 `md5(app.tgz)` 一致（本次构建为 `2634aac317187e50fdc9512158e881ee`）；二进制为 x86-64 静态链接。
- 真实二进制生命周期冒烟测试（临时副本，未安装到系统）通过：初始 status=3 → start=0（socket 生成，进程参数含 `-socket/-data/-library`）→ 经 unix socket 请求 `GET /api/health` 返回 `{"ok":true,"version":"1.0.0"}`（HTTP 200）、`GET /` 返回内嵌前端（HTTP 200）→ status=0 → stop=0（socket/PID 清理、进程退出）→ status=3。
- 替身二进制阶段还验证了：重复 start 幂等、`TRIM_DATA_SHARE_PATHS` 缺失回退到 `$TRIM_PKGVAR/library`、缺失二进制及未知参数时非零退出并记录错误；替身只存在于临时目录，未进入本仓库或真实包。
- **真实 fnOS 安装/生命周期验证**：在 fnOS 1.2.1202 x86_64 上通过应用中心手动安装（未签名确认）成功，`app status` 为 `running`；`/vol1/@appcenter/moyue/app.sock` 的 `/api/health` 与 `/app/moyue/api/health` 均返回 `{"ok":true,"version":"1.0.0"}`；执行 `app stop` / `app start` 后状态与健康检查均恢复。
- **仍待验证**：开发者签名（本包未签名，不能上架）；登录后的网关 iframe 浏览器 UI 未在本机会话中通过自动登录验证，但应用进程、桌面入口配置、数据共享和 socket 健康检查已验证。
