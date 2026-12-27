# DBGold 产品宣传片

[客户演示版](output/DBGold.mp4) 和 [官网版](output/DBGold-web.mp4) 的内容相同，时长均为 2 分 30 秒。前者适合投影和离线演示，后者降低了码率，适合嵌入官网。两个文件均为 1920 × 1080、30 fps、H.264、AAC 立体声，片中已显示简体中文字幕。

提供[无字幕封面](output/DBGold-cover.jpg)和[独立 SRT 字幕](output/DBGold.zh-CN.srt)。SRT 供修改文案或二次剪辑使用，直接播放视频时无需再叠加。支持章节的播放器可按功能跳转。

## 演示场景

使用 DBGold 仓库的实际前端页面，配合虚构的数据库连接、任务和查询结果。页面操作通过本机 Playwright 演示，画面经过剪辑、缩放和高亮。任务耗时、监控曲线和比对结果仅供演示。采集脚本拦截请求并返回样例，整个制作过程无需连接生产数据库。

单次迁移以商城库的三张表为例。客户 120 行、订单 350 行、商品 80 行，共 550 行。增量同步单独演示新增订单的情况。回到单次迁移报告时，核对原先的 350 笔订单，接着检查表结构和全量内容。

| 起点 | 主题 |
| --- | --- |
| 00:00 | 商城数据库从 MySQL 迁往达梦 |
| 00:12 | 连接管理、兼容性评估和零日期风险 |
| 00:35 | 选表、确认重建、自动预检和执行日志 |
| 00:54 | Excel 批量任务校验 |
| 01:05 | 增量同步和预检 |
| 01:21 | 迁移速度、同步延迟和异常 |
| 01:35 | 任务中心、迁移报告和逐表行数 |
| 01:49 | 订单金额、结构比对和全量内容比对 |
| 02:05 | 查询中心 |
| 02:14 | 工单、用户角色和登录历史 |
| 02:25 | 品牌片尾 |

## 在这台 Mac 上重新生成

在仓库根目录执行以下命令。使用现有素材时，无需启动 DBGold、登录、访问数据库或重新合成语音。已安装的项目依赖在本机可直接使用。

```bash
cd demo
./build.sh
```

这个命令重新绘制 4500 帧，生成封面和字幕，合成声音，输出两份 MP4 并解码检查。输出会替换 `output/` 下的同名文件。需要降低并发时可用 `JOBS=2 ./build.sh`。

| 命令 | 适用场景 |
| --- | --- |
| `./build.sh capture` | 可选。用本机 Chrome 重新采集界面，需要上级目录里已有 `frontend/dist/`。前端改版后要复核裁剪坐标。 |
| `./build.sh voice` | 可选。使用本机普通话模型重新生成旁白，适用于口播内容变动。 |
| `./build.sh render` | 只更新画面、封面和字幕。 |
| `./build.sh finish` | 沿用上一次渲染的画面，重新混音和封装两个版本。 |
| `./build.sh verify` | 检查两份成片，记录帧数、声道、时长、响度和真峰值。 |

## 修改素材与时间线

- [制作简报](plan.md)说明了展示重点和功能边界。
- [分句脚本](src/script.json)按秒记录起点、终点和字幕。可选第四项控制合成语音的读音。变更文案后依次运行 `./build.sh voice` 和 `./build.sh`。
- [绘制与动效](src/draw.cjs)控制镜头、图形、鼠标位置和字幕。[章节](src/chapters.json)控制播放器跳转点。[构建程序](src/film.cjs)负责并行编码、响度处理、封装与解码检查。
- [界面素材](assets/ui/)为 2880 × 1800 的 PNG，镜头坐标按 1440 × 900 的页面计算。素材采集由 [迁移配置](src/captureA.cjs)、[监控与核对](src/captureB.cjs)、[查询与协作](src/captureC.cjs) 三个脚本完成。品牌图标来自仓库的 `frontend/public/favicon.png`。
- [音轨](assets/audio/)含本机合成的普通话旁白 `Narration.wav` 和用 Sound 生成的原创器乐配乐 `Undercurrent.wav`。重建视频会直接读取这两份文件。

## 在另一台 Apple Silicon Mac 上恢复环境

本机使用 Node.js 26、npm、系统中文字体和项目内的 FFmpeg。首次安装 Node 依赖时，构建脚本会通过 npm 按锁文件恢复。完整视频重建需要保留 `assets/`、`src/`、`build.sh`、`package.json` 和 `package-lock.json`。已有旁白时，重建视频无需下载语音模型。

仅重新合成旁白时才需要 Python 3.12、NumPy、sherpa-onnx 2.0.4 和 [Kokoro v1.1 中文模型](https://github.com/k2-fsa/sherpa-onnx/releases/download/tts-models/kokoro-multi-lang-v1_1.tar.bz2)。本机已保留模型和 Python 依赖。若要从空环境恢复，可在 `demo/` 下执行以下命令。

```bash
mkdir -p build
python3.12 -m venv build/venv
build/venv/bin/python -m pip install 'numpy==2.3.5' 'sherpa-onnx==2.0.4'
curl -fL https://github.com/k2-fsa/sherpa-onnx/releases/download/tts-models/kokoro-multi-lang-v1_1.tar.bz2 -o build/kokoro.tar.bz2
echo '6875844c082121da6e448dcb1e7f22f579042589e48611907a7d4913e88bed62  build/kokoro.tar.bz2' | shasum -a 256 -c - && tar -xjf build/kokoro.tar.bz2 -C build
PYTHON="$PWD/build/venv/bin/python" ./build.sh voice
./build.sh
```
