package invalid.trace.trace.cmd.trace_mobile.internal.appupdater

import androidx.core.content.FileProvider

/**
 * Dedicated FileProvider subclass for LAN APK updates so AGP Manifest Merger
 * never collides with MyGo host's androidx.core.content.FileProvider
 * (${applicationId}.mygo.files).
 */
class UpdateFileProvider : FileProvider()
