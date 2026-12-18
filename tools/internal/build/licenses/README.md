# 随包许可补充

核对日期：2026-11-08。只保存官方依赖的许可原文，不保存依赖源码；打包不在线获取许可。

`github.com/yeqown/reedsolomon v1.0.0` 的 Go 模块归档没有 LICENSE。官方仓库下一提交 `c5f4bc9af094852b52e593a5f964647c43028c51` 只新增 MIT LICENSE，源码未变，故将其逐字保存为 `reedsolomon-v1.0.0.txt`，由打包工具嵌入此精确版本的通知。

- 官方许可：[固定提交的 LICENSE](https://github.com/yeqown/reedsolomon/blob/c5f4bc9af094852b52e593a5f964647c43028c51/LICENSE)。
- 版本关系：[v1.0.0 与许可提交的比较](https://github.com/yeqown/reedsolomon/compare/v1.0.0...c5f4bc9af094852b52e593a5f964647c43028c51)，仅增加 LICENSE。
- 原文 SHA-256：`58fb0c85bfc183bad46c47dd38ac17e3372d86c1fcb65bce880fa1d964424f69`；包括原文的大小写与换行，未作修正。

补充只适用于 `v1.0.0`。升级到模块归档自带 LICENSE 的版本后移除此补充；其他模块缺少许可文件时打包返回错误，不生成含空白许可声明的交付包。

## 移动端（`cmd/trace-mobile`）Android 第三方许可与通知原文

核对日期：2026-12-06。由 `tools/internal/build.MobileThirdPartyNotices` 嵌入移动端 `THIRD-PARTY-NOTICES.txt`（并在 `tools/internal/build/mobile_notices_test.go` 中对照 `cmd/trace-mobile/internal/*/kotlin/build.gradle.kts` 与 MyGo Android 宿主配置做版本漂移门禁）：

| 文件 | 适用组件 | 来源 | 原文 SHA-256 |
| --- | --- | --- | --- |
| `apache-2.0.txt` | AndroidX CameraX `1.6.2`、`androidx.core:core:1.16.0`、`com.google.zxing:core:3.5.4` 及 MyGo Android 宿主 Apache-2.0 依赖 | `androidx.camera:camera-core:1.6.2` AAR `META-INF/androidx/camera/camera-core/LICENSE.txt`（标准 Apache License 2.0 条款 §1–§9） | `a6cba85bc92e0cff7a450b1d873c0eaa2e9fc96bf472df0247a26bec77bf3ff9` |
| `libyuv-bsd-3-clause.txt` | CameraX `camera-core:1.6.2` 内置 JNI `libyuv`（`libimage_processing_util_jni.so`） | Chromium `libyuv` 上游 `LICENSE`（BSD-3-Clause） | `2b2cc1180c7e6988328ad2033b04b80117419db9c4c584918bbb3cfec7e9364f` |
| `zxing-notice.txt` | `com.google.zxing:core:3.5.4` | [ZXing `zxing-3.5.4` 上游 `NOTICE`](https://github.com/zxing/zxing/blob/zxing-3.5.4/NOTICE)（Barcode4J 与 JCommander 声明） | `f7b6d2e519508888baf9202545499e38e57870ddb53bc41850de35c1e8779b00` |
