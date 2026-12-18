package invalid.trace.trace.cmd.trace_mobile.internal.appupdater

import android.content.Context
import android.content.Intent
import android.content.pm.PackageInfo
import android.content.pm.PackageManager
import android.net.Uri
import android.os.Build
import android.provider.Settings
import androidx.core.content.FileProvider
import androidx.core.content.pm.PackageInfoCompat
import dev.mygo.Native
import java.io.File
import java.security.MessageDigest

fun makeUpdater(): Updater = AndroidAppUpdater()

private class AndroidAppUpdater : Updater {
    override fun getAppInfo(): AppInfo {
        val ctx = Native.context
        val pm = ctx.packageManager
        val pkgName = ctx.packageName
        val pkgInfo = getInstalledPackageInfo(pm, pkgName)
        val updatesDir = ensureUpdatesDir(ctx)
        val abis = Build.SUPPORTED_ABIS?.filter { it.isNotBlank() } ?: emptyList()
        return AppInfo(
            packageName = pkgName,
            versionName = pkgInfo.versionName ?: "",
            versionCode = PackageInfoCompat.getLongVersionCode(pkgInfo),
            supportedABIs = abis,
            certSHA256 = extractFirstCertSha256(pkgInfo),
            updatesDir = updatesDir.canonicalPath,
            canRequestPackageInstalls = pm.canRequestPackageInstalls(),
            sdkInt = Build.VERSION.SDK_INT.toLong(),
        )
    }

    override fun inspectArchive(apkPath: String): ArchiveInfo {
        val ctx = Native.context
        val file = ensureInsideUpdatesDir(ctx, apkPath, requireApkExt = true)
        val pm = ctx.packageManager
        val pkgInfo = getArchivePackageInfo(pm, file.canonicalPath)
            ?: throw IllegalArgumentException("无法解析安装包，文件可能已损坏")

        val archivePkg = pkgInfo.packageName.orEmpty()
        if (archivePkg.isEmpty()) {
            throw IllegalArgumentException("安装包缺少有效的应用包名")
        }
        if (archivePkg != ctx.packageName) {
            throw IllegalArgumentException("安装包应用标识（$archivePkg）与当前应用（${ctx.packageName}）不一致，无法覆盖安装")
        }

        val archiveCert = extractFirstCertSha256(pkgInfo)
        if (archiveCert.isEmpty()) {
            throw IllegalArgumentException("安装包缺少有效的签名证书，无法安装")
        }
        val installedInfo = getInstalledPackageInfo(pm, ctx.packageName)
        val installedCert = extractFirstCertSha256(installedInfo)
        if (installedCert.isNotEmpty() && !archiveCert.equals(installedCert, ignoreCase = true)) {
            throw IllegalArgumentException("安装包签名与当前已安装版本不一致，无法覆盖安装")
        }

        val minSdk = pkgInfo.applicationInfo?.minSdkVersion?.toLong() ?: 0L
        return ArchiveInfo(
            packageName = archivePkg,
            versionName = pkgInfo.versionName ?: "",
            versionCode = PackageInfoCompat.getLongVersionCode(pkgInfo),
            certSHA256 = archiveCert,
            minSDK = minSdk,
        )
    }

    override fun canRequestPackageInstalls(): Boolean {
        return Native.context.packageManager.canRequestPackageInstalls()
    }

    override fun openUnknownSourcesSettings() {
        val act = Native.activity
        val ctx = act ?: Native.context
        val intent = Intent(
            Settings.ACTION_MANAGE_UNKNOWN_APP_SOURCES,
            Uri.parse("package:${ctx.packageName}"),
        )
        if (act == null) {
            intent.addFlags(Intent.FLAG_ACTIVITY_NEW_TASK)
        }
        ctx.startActivity(intent)
    }

    override fun installAPK(apkPath: String) {
        val ctx = Native.context
        if (!ctx.packageManager.canRequestPackageInstalls()) {
            throw SecurityException("尚未开启“允许安装未知应用”权限")
        }
        val file = ensureInsideUpdatesDir(ctx, apkPath, requireApkExt = true)
        val authority = "${ctx.packageName}.update.fileprovider"
        val uri = FileProvider.getUriForFile(ctx, authority, file)
        val intent = Intent(Intent.ACTION_VIEW).apply {
            setDataAndType(uri, "application/vnd.android.package-archive")
            addFlags(Intent.FLAG_GRANT_READ_URI_PERMISSION)
            addFlags(Intent.FLAG_ACTIVITY_NEW_TASK)
        }
        ctx.startActivity(intent)
    }

    override fun cleanupOldAPKs(keepPath: String): Long {
        val updatesDir = File(Native.context.cacheDir, "updates")
        if (!updatesDir.exists() || !updatesDir.isDirectory) {
            return 0L
        }
        val rootCanonical = updatesDir.canonicalFile
        val keepCanonical = if (keepPath.isNotBlank()) {
            runCatching { File(keepPath).canonicalFile }.getOrNull()
        } else {
            null
        }
        var freed = 0L
        val entries = rootCanonical.listFiles() ?: return 0L
        for (child in entries) {
            val childCanon = runCatching { child.canonicalFile }.getOrNull() ?: continue
            if (!isStrictlyInside(rootCanonical, childCanon)) {
                continue
            }
            if (keepCanonical != null && childCanon == keepCanonical) {
                continue
            }
            if (!child.isFile) {
                continue
            }
            val lower = child.name.lowercase()
            if (lower.endsWith(".apk") || lower.endsWith(".part") || lower.endsWith(".tmp")) {
                val sz = child.length()
                if (child.delete() && sz > 0) {
                    freed += sz
                }
            }
        }
        return freed
    }

    override fun close() {
        // Stateless wrapper; no resources to release.
    }

    private fun ensureUpdatesDir(ctx: Context): File {
        val dir = File(ctx.cacheDir, "updates")
        if (!dir.exists()) {
            dir.mkdirs()
        }
        return dir.canonicalFile
    }

    private fun ensureInsideUpdatesDir(ctx: Context, rawPath: String, requireApkExt: Boolean): File {
        val trimmed = rawPath.trim()
        if (trimmed.isEmpty()) {
            throw IllegalArgumentException("安装包路径为空")
        }
        val rootCanonical = ensureUpdatesDir(ctx)
        val target = File(trimmed).canonicalFile
        if (!isStrictlyInside(rootCanonical, target)) {
            throw SecurityException("拒绝访问更新缓存目录之外的文件")
        }
        if (requireApkExt && !target.name.lowercase().endsWith(".apk")) {
            throw IllegalArgumentException("安装包文件扩展名不正确")
        }
        if (!target.exists() || !target.isFile || target.length() <= 0L) {
            throw IllegalArgumentException("安装包文件不存在或为空")
        }
        return target
    }

    private fun isStrictlyInside(rootCanonical: File, targetCanonical: File): Boolean {
        val rootPath = rootCanonical.path
        val targetPath = targetCanonical.path
        if (targetPath == rootPath) {
            return false
        }
        val prefix = if (rootPath.endsWith(File.separator)) rootPath else rootPath + File.separator
        return targetPath.startsWith(prefix)
    }

    private fun getInstalledPackageInfo(pm: PackageManager, pkgName: String): PackageInfo {
        val info = when {
            Build.VERSION.SDK_INT >= Build.VERSION_CODES.TIRAMISU -> {
                pm.getPackageInfo(
                    pkgName,
                    PackageManager.PackageInfoFlags.of(PackageManager.GET_SIGNING_CERTIFICATES.toLong()),
                )
            }
            Build.VERSION.SDK_INT >= Build.VERSION_CODES.P -> {
                @Suppress("DEPRECATION")
                pm.getPackageInfo(pkgName, PackageManager.GET_SIGNING_CERTIFICATES)
            }
            else -> {
                @Suppress("DEPRECATION")
                pm.getPackageInfo(pkgName, PackageManager.GET_SIGNATURES)
            }
        }
        if (extractFirstCertSha256(info).isEmpty() && Build.VERSION.SDK_INT >= Build.VERSION_CODES.P) {
            val fallback = runCatching {
                @Suppress("DEPRECATION")
                pm.getPackageInfo(pkgName, PackageManager.GET_SIGNATURES)
            }.getOrNull()
            if (fallback != null && extractFirstCertSha256(fallback).isNotEmpty()) {
                return fallback
            }
        }
        return info
    }

    private fun getArchivePackageInfo(pm: PackageManager, apkPath: String): PackageInfo? {
        val info = when {
            Build.VERSION.SDK_INT >= Build.VERSION_CODES.TIRAMISU -> {
                pm.getPackageArchiveInfo(
                    apkPath,
                    PackageManager.PackageInfoFlags.of(PackageManager.GET_SIGNING_CERTIFICATES.toLong()),
                )
            }
            Build.VERSION.SDK_INT >= Build.VERSION_CODES.P -> {
                @Suppress("DEPRECATION")
                pm.getPackageArchiveInfo(apkPath, PackageManager.GET_SIGNING_CERTIFICATES)
            }
            else -> {
                @Suppress("DEPRECATION")
                pm.getPackageArchiveInfo(apkPath, PackageManager.GET_SIGNATURES)
            }
        }
        if (info != null && extractFirstCertSha256(info).isEmpty() && Build.VERSION.SDK_INT >= Build.VERSION_CODES.P) {
            val fallback = runCatching {
                @Suppress("DEPRECATION")
                pm.getPackageArchiveInfo(apkPath, PackageManager.GET_SIGNATURES)
            }.getOrNull()
            if (fallback != null && extractFirstCertSha256(fallback).isNotEmpty()) {
                return fallback
            }
        }
        return info
    }

    private fun extractFirstCertSha256(info: PackageInfo): String {
        val certBytes: ByteArray? = if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.P) {
            val si = info.signingInfo
            val sigs = when {
                si == null -> null
                si.hasMultipleSigners() -> si.apkContentsSigners
                else -> si.signingCertificateHistory ?: si.apkContentsSigners
            }
            sigs?.firstOrNull()?.toByteArray() ?: run {
                @Suppress("DEPRECATION")
                info.signatures?.firstOrNull()?.toByteArray()
            }
        } else {
            @Suppress("DEPRECATION")
            info.signatures?.firstOrNull()?.toByteArray()
        }
        if (certBytes == null || certBytes.isEmpty()) {
            return ""
        }
        val digest = MessageDigest.getInstance("SHA-256").digest(certBytes)
        val sb = StringBuilder(digest.size * 2)
        for (b in digest) {
            sb.append(String.format("%02x", b.toInt() and 0xff))
        }
        return sb.toString()
    }
}
