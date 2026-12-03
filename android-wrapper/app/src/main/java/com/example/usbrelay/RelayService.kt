package com.example.usbrelay

import android.app.Notification
import android.app.NotificationChannel
import android.app.NotificationManager
import android.app.Service
import android.content.Context
import android.content.Intent
import android.content.pm.ServiceInfo
import android.os.Build
import android.os.IBinder
import android.os.PowerManager
import java.io.File

class RelayService : Service() {
    @Volatile
    private var isRunning = false
    @Volatile
    private var activePort = "7080"
    private var relayProcess: Process? = null
    private var wakeLock: PowerManager.WakeLock? = null

    override fun onCreate() {
        super.onCreate()
        createNotificationChannel()
        val notification = buildNotification(activePort)

        if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.UPSIDE_DOWN_CAKE) {
            startForeground(1, notification, ServiceInfo.FOREGROUND_SERVICE_TYPE_SPECIAL_USE)
        } else {
            startForeground(1, notification)
        }

        val pm = getSystemService(Context.POWER_SERVICE) as PowerManager
        wakeLock = pm.newWakeLock(PowerManager.PARTIAL_WAKE_LOCK, "usbrelay:wakelock").apply {
            acquire()
        }
    }

    override fun onStartCommand(intent: Intent?, flags: Int, startId: Int): Int {
        val requestedPort = intent?.getStringExtra("port")?.takeIf { it.isNotBlank() } ?: "7080"
        if (requestedPort != activePort) {
            activePort = requestedPort
            val nm = getSystemService(NotificationManager::class.java)
            nm.notify(1, buildNotification(activePort))
            relayProcess?.destroy()
        }
        ensureRelayLoop()
        return START_STICKY
    }

    private fun ensureRelayLoop() {
        if (isRunning) return
        isRunning = true

        val bin = File(applicationInfo.nativeLibraryDir, "librelay.so")
        val logFile = File(filesDir, "relay-server.log")

        Thread {
            while (isRunning) {
                val targetPort = activePort
                try {
                    val proc = ProcessBuilder(bin.absolutePath, "-l", "127.0.0.1:$targetPort", "-level", "warn")
                        .redirectErrorStream(true)
                        .redirectOutput(ProcessBuilder.Redirect.to(logFile))
                        .start()
                    relayProcess = proc
                    proc.waitFor()
                } catch (_: Exception) {
                }
                if (isRunning) {
                    Thread.sleep(500)
                }
            }
        }.start()
    }

    private fun createNotificationChannel() {
        if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.O) {
            val channel = NotificationChannel(
                "usb_relay_ch",
                "USB Relay Service",
                NotificationManager.IMPORTANCE_LOW
            )
            val nm = getSystemService(NotificationManager::class.java)
            nm.createNotificationChannel(channel)
        }
    }

    private fun buildNotification(port: String): Notification {
        val builder = if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.O) {
            Notification.Builder(this, "usb_relay_ch")
        } else {
            @Suppress("DEPRECATION")
            Notification.Builder(this)
        }
        return builder
            .setContentTitle("USB Relay 실행 중")
            .setContentText("로컬 프록시 중계 활성 (127.0.0.1:$port)")
            .setSmallIcon(android.R.drawable.stat_sys_upload_done)
            .setOngoing(true)
            .build()
    }

    override fun onDestroy() {
        isRunning = false
        relayProcess?.destroy()
        relayProcess = null
        wakeLock?.let { if (it.isHeld) it.release() }
        wakeLock = null
        stopForeground(STOP_FOREGROUND_REMOVE)
        super.onDestroy()
    }

    override fun onBind(intent: Intent?): IBinder? = null
}
