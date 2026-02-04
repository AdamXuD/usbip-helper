# USBIP-HELPER

> ❗项目由AI生成，请仔细甄别。

## 使用场景

如果你跟我一样，具有如下需求：

- 使用Windows作为虚拟机宿主机，想向Hyper-V虚拟机中直通USB设备

- 使用USBIP在Windows主机和Linux虚拟机之间共享USB设备

那么你可能会遇到以下问题：

- 在虚拟机中使用USBIP共享的USB设备无法开机自动挂载

- 最终你选择开机脚本或其他东西来挂载USB设备，但是USBIP的`busid`每次重启后都有概率会变化

- 或者你有频繁插拔该设备的需求，希望每次插入该设备能自动挂载

那么太棒了，这个东西就是为了解决这个问题准备的！

## 功能

USBIP-HELPER分为`Server`和`Client`两个部分：

### Server

作为一个托盘程序运行在Windows主机上，负责监控USB设备的插拔事件，并通过网络通知Client。

- 轮询USB设备列表，发现指定设备（通过VID和PID识别）插入时自动Share，并获取其`busid`

- 通过HTTP的方式将已插入的指定设备的`busid`暴露在一个简单的API接口上

### Client

作为一个普通进程运行在Linux上，负责监听Server的通知，并自动挂载USB设备。

- 通过轮询Server的API接口，获取目前已暴露的设备的`busid`

- 对比上次获取的`busid`，如果有新增的设备，并且该设备在setting.json的白名单中，则自动挂载命令

- 支持挂载后执行自定义脚本

## 安装与使用案例

以我使用的宿主机Windows Server 2025虚拟机OpenWRT 24.10.5为例：

- 宿主机Windows Server 2025
- 虚拟机Hyper-V，安装OpenWRT 24.10.5
- USB设备：Realtek RTL8192EU无线网卡（VID: 0bda，PID: 818b）

### Server端（Windows）

1. 下载代码`git clone`

2. 编译`go build -ldflags="-H=windowsgui" -o usbipd-tray.exe`

3. 首次运行该程序并生成`setting.json`，退出并编辑该文件，视需求更改端口、地址及扫描间隔，并添加需要监控的USB设备：

   ```json
   {
     "devices": ["0bda:818b"],
     "scan_interval_sec": 3,
     "http_addr": ":4560",
     "http_path": "/usb"
   }
   ```

4. 重新运行该程序，确认托盘图标显示，右键托盘图标点击`Log`，插入USB设备观察Log输出，若如下显示则表示程序正在运行。

   ```
   [01:47:16] [INFO] USBIPD Helper starting
   [01:47:16] [INFO] HTTP listening on :4560 (state: /usb)
   [01:47:20] [INFO] USB change detected
   [01:47:20] [WARN] Unbind 1-5
   [01:47:20] [INFO] Bind 0bda:818b 5-2
   ```

5. 可以自己想办法开机自动启动该程序，例如放入启动文件夹或注册表等

### Client端（OpenWRT）

1. 在Windows设备中下载代码`git clone`

2. 交叉编译

   ```powershell
   set GOOS=linux
   set GOARCH=amd64
   go build -o usbip-client
   ```

3. 上传`usbip-client`到OpenWRT虚拟机中，并赋予可执行权限：

   ```sh
   chmod -R 0755 usbip-client
   ```

4. 安装usbip工具：

   ```sh
   opkg update
   opkg install usbip-client
   ```

5. 首次运行该程序并生成`setting.json`，退出并编辑该文件，视需求更改端口、地址及扫描间隔，并添加需要监控的USB设备（若`allow_devices`为null则表示允许所有设备）：

   ```json
   {
     "server": "192.168.1.1",
     "port": 4560,
     "path": "/usb",
     "poll_interval_sec": 5,
     "allow_devices": ["0bda:818b"]
   }
   ```

6. 运行该程序：

   ```sh
   ./usbip-client
   ```

7. 插入USB设备，观察Log输出，若如下显示则表示程序正常运行并与`Server`端通信正常：

   ```
   [02:39:31] USBIP client started
   [02:39:31] Executable dir: /root/usbip-client
   [02:39:31] Allow devices (hot reload): [0bda:818b]
   [02:39:31] Reload allow_devices: [0bda:818b]
   [02:39:31] State changed
   [02:39:31] Attach 0bda:818b (5-2)
   [02:39:31] Waiting for USB ready: 0bda:818b
   ```

8. 若希望设备插入并成功挂载后自动执行脚本，可在程序目录下创建对应`{vid}-{pid}.sh`的脚本文件，例如我的`0bda-818b.sh`，内容如下：

   ```sh
   #!/bin/sh
   # 插入后自动重启无线网卡功能保证其能正常工作
   uci set wireless.radio1.disabled='1'
   uci set wireless.default_radio1.disabled='1'
   uci commit wireless
   wifi reload
   sleep 5
   uci set wireless.radio1.disabled='0'
   uci set wireless.default_radio1.disabled='0'
   uci commit wireless
   wifi reload
   ```

9. 给脚本添加可执行权限：

   ```sh
   chmod +x 0bda-818b.sh
   ```

10. 重新运行`usbip-client`，插入USB设备，观察Log输出，确认脚本被执行。

    ```
    [02:39:32] Run script: /root/usbip-client/0bda-818b.sh
    ```

11. 可以自己想办法开机自动启动该程序，如在`系统->启动项->本地启动脚本`中添加：

    ```sh
    /root/usbip-client/usbip-client > /root/usbip-client/out.log  2>&1 &
    ```

## 致谢

项目主要由以下AI贡献：

- OpenAI ChatGPT（95%）

- GitHub Copilot（5%）

感谢以下开源项目提供的支持：

- [usbip-win](https://github.com/dorssel/usbipd-win)

- [Bootstrap ICON](https://github.com/twbs/icons)（提供托盘图标）
