# Disk Bench 运行权限清单与拆分边界

0.1.41 已完成 Web 与磁盘任务的进程拆分。下文保留改造前的权限清单，并说明当前实现和验收边界。

## 0.1.41 实现

- root 生命周期脚本启动 `diskbench --supervise`，它只运行磁盘任务引擎，保持原历史目录、备份目录与任务校验逻辑。
- 任务引擎通过 UID/GID 切换启动 `diskbench --web-pipe`，清空附加用户组。Web 拒绝以 UID 0 启动，并设置 `NoNewPrivs`，阻止通过 setuid 或文件 capabilities 重新提权。
- Web 创建应用 Unix socket，负责页面、API、管理员鉴权和参数初步校验。应用网关仍连接原来的 `app.sock` 路径，该路径指向应用用户所有的 `.web-run/app.sock`。
- root 任务端不监听任何 HTTP、TCP 或 Unix socket；只通过创建子进程时继承的两根匿名管道通信。
- 请求使用固定操作及受限参数。原始设备身份、写入确认、系统盘/挂载状态、任务冲突、TRIM 目标等由原任务引擎独立复核。没有通用命令、文件路径读写或任意 ioctl 接口。
- 包内任务程序、工具与运行库保持 root 所有且普通用户不可写。历史与备份目录对 Web 不可直接访问，Web 通过任务端导出报告、查询或删除指定任务记录。
- 报告分块传输并限制每个请求的在途数据量，慢速下载不阻塞其他任务的查询、停止操作。
- 普通文件测速也暂由原任务引擎执行，以保留已有目标目录访问行为；没有扩大 Web 用户的磁盘或目录权限。

实际 Linux 集成测试检查进程 UID/GID、socket 所有者、capabilities、NoNewPrivs 和 root 进程的文件描述符；同时验证静态页面、磁盘列表、任务创建/取消和历史保留。真实 NAS 上仍需按同样标准检查 fnOS 账户、网关和设备操作。

## 0.1.42 启动、临时文件与数据保护

- 生命周期脚本在有限时间内检查 supervisor 身份和网页 socket 就绪。后台退出时返回失败并写入平台错误提示；超时优先正常停止，不强制结束未完成的设备 I/O。
- Linux 文件测速先核对重新枚举的存储空间，再解析真实路径，使用逐级 `openat/O_NOFOLLOW` 固定目录。测速文件创建后立即解除目录项，通过固定文件描述符供 fio 使用；路径被替换不能把 fio 重定向到其他文件。取消、进程终止或重启均由内核回收文件。
- 卸载分别提供历史与修复备份的保留/删除选择，默认均保留，目录与软链接检查在删除前完成。保留历史仍不复制数据。
- 日志每份 5 MiB，另保留 3 份轮转文件；修复备份总量上限 8 GiB、至少保留 1 GiB 空间，容量不足时在设备写回前停止。

### 文件测速目录的审核例外说明

本应用不是文件浏览器，不提供任意路径的读取、上传或删除接口。客户端选定的测速目录必须匹配任务端重新枚举的本地存储空间；报告和历史使用受限任务 ID。

为保留系统盘和外接盘测速，除 `/volN` 外，仍允许枚举到的本地外接挂载点和核对为系统盘的 `/tmp`、`/var/tmp`。这些目录只用于上述匿名测速文件，不作为通用文件访问根。普通敏感系统目录（如 `/etc`、`/usr`、`/root`）以及指向这些目录的符号链接被拒绝；远程文件系统不提供测速目标。

**若审核规则要求所有文件操作一律位于 `/vol*`，此功能仍需审核方明确允许硬件检测工具的受控目录例外。上述加固不等于获得例外批准，也不宣称已满足这条绝对路径限制。** 单纯更换接口参数名称不能消除规则差异。

## 改造前的进程身份（0.1.40 及之前）

- `package/diskbench/config/privilege` 设置 `defaults.run-as=root`。
- `package/diskbench/cmd/main` 直接启动 `server/diskbench`，没有切换到应用用户，也没有降权步骤。
- `backend/main.go` 在同一进程中创建任务管理器、网页/API 处理器，并监听应用 Unix socket；独立运行时监听 TCP。
- 因此按旧正式包的启动流程，网页、API、设备查询、扫描、修复、测速及其子进程都继承 root，当时没有独立的普通用户 Web 服务。
- `X-Trim-Isadmin` 只校验访问者是否为 NAS 管理员，不能降低进程的操作系统权限。

最终验收还应通过目标 NAS 上的进程 UID/GID 和实际监听者核对，不能仅根据 manifest、用户名字段或应用网关判断。

## 现有功能及权限需求

| 功能 | 具体操作 | 权限需求及当前归属 | 主要实现 |
| --- | --- | --- | --- |
| 网页与 API | 提供静态资源、HTTP 请求处理、进度和报告响应 | 普通应用用户 | `backend/main.go`、`backend/server.go` |
| SMART、原始日志、设备唤醒 | 执行 smartctl，访问块设备及设备控制接口 | 受限特权任务端；取决于设备权限与命令要求 | `backend/device_service.go`、`backend/smart_report.go`、`backend/scan_diagnostics.go` |
| 坏道扫描与异常地址定位 | 打开 `/dev/...`，执行 O_DIRECT 只读读取及容量、扇区查询 | 受限特权任务端；需要块设备读取权限 | `backend/scan_read_linux.go` |
| NVMe 识别、自检及日志 | NVMe 管理 ioctl，读取 Identify/日志，启动与中止固件自检 | 受限特权任务端；涉及设备控制权限 | `backend/scan_nvme_linux.go` |
| 慢区修复 | 独占打开原始盘，备份原数据、原址写回、同步和复读校验 | 受限特权任务端；需要原始盘读写权限 | `backend/scan_repair_linux.go`、`backend/scan_repair.go` |
| 原始盘测速 | fio 对原始块设备执行读、写或混合访问 | 受限特权任务端；写入仍须保留既有设备确认和保护条件 | `backend/job_manager.go`、`backend/speed_live.go` |
| 测速前 TRIM | fstrim 对选定文件系统执行 FITRIM | 受限特权任务端；通常需要 CAP_SYS_ADMIN | `backend/job_manager.go` 的 `trimStorageSpace` |
| 文件测速 | 在指定目录创建测速文件、预写入、fio 读取/写入并清理 | 本身只需目标目录权限；当前仍由任务端执行以保留目录访问行为 | `backend/job_manager.go` 的 `runSpeed`、`awaitOpenBenchmark` |
| eMMC 寿命、型号及固件 | 读取 `/sys/class/block/mmcblkN/device/` 的只读属性 | 通常无需 root；当前合并在任务端设备查询中 | `backend/device_lifetime.go` |
| 基础枚举、挂载与负载信息 | lsblk、findmnt、公开 sysfs 统计及只读存储拓扑查询 | 通常无需 root；当前由任务端统一枚举和独立复核 | `backend/device_service.go`、`backend/scan_load_linux.go` |
| 历史、报告与应用日志 | 读写应用自己的数据目录 | 任务端保留旧 root 数据与属主；Web 通过受限接口访问，不能直接读写私有数据目录 | `backend/job_manager.go`、`backend/scan_issues.go`、`backend/scan_report*.go` |
| 安装、启动与卸载准备 | 创建运行目录、设置属主和权限、启动/停止进程、按选择清理应用数据 | 可由生命周期脚本短时使用 root | `package/diskbench/cmd/` |

需要块设备权限不等于每个系统调用都必须以 UID 0 运行；上表按保留完整功能且避免把磁盘管理权限交给 Web 进程来划分。文件测速还需满足目标目录的写入授权，应用用户不能默认写入所有 `/volN` 根目录。

按当前交付源码，未包含 SSH/VNC/RDP/Web 终端服务、docker.sock 接入或面向用户的任意 shell 命令执行接口。开发诊断目录不属于正式应用内容。

## 当前实现的权限边界与验收要求

1. 页面与全部 HTTP/API 监听由普通 `diskbench` 应用用户承担。fnOS 网关后面的 Unix socket 也属于 Web 监听，不能继续由 root Web 进程持有。
2. root 仅用于启动准备和单独的设备任务端。任务端不提供网页、公开 HTTP API 或远程终端；可采用启动时建立的私有管道传递固定格式请求，避免新增 root 网络监听。
3. 特权请求只允许固定操作、已枚举设备和有界参数。特权端自行复核设备身份、挂载/系统盘状态、并发冲突及确认条件，不只信任 Web 提交的检查结果。
4. 不提供通用执行命令、任意 ioctl、任意文件读写或任意路径 TRIM 的接口；SMART/fio 使用固定程序位置和受限参数。
5. 不通过将 Web 用户加入全局 disk 组、给 Web 二进制授予宽泛 capabilities 或开放通用 sudo 权限来代替职责拆分。
6. 保留历史目录、备份目录和旧 root 文件，不迁移内容或把它们交给 Web 用户；升级时保护私有数据目录访问权限。原始修复备份仍按敏感数据单独保护。
7. 测速文件目录按需授权；系统盘文件测速可使用已核对归属的临时目录。保留独占修复、写入确认、TRIM 限制、取消、续扫和任务冲突控制。
8. 验收检查实际进程 UID/GID、HTTP/Unix socket 的持有者和特权任务端能接受的操作。再验证非法设备、任意命令/路径和非应用调用者均被拒绝。

`config/privilege` 仍保留 `run-as=root`，仅用于启动及设备任务端；Web 通过启动时的实际 UID/GID 切换降权。不能只把 `run-as` 改成 `package`：这会让直接访问原始盘、SMART、NVMe 自检和 TRIM 的代码失去必要权限。也不能只在前面增加一个普通用户代理而保留 root HTTP 后端。

平台参考：[fnOS 应用权限](https://developer.fnnas.com/docs/core-concepts/privilege/)。平台文档允许 root 生命周期脚本通过 `runuser` 等方式启动应用用户服务；具体进程拆分还需由应用实现。
