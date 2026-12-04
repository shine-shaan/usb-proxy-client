
# usb proxy client

this client is for usb tethering required device user

you may use mobile data with this client

> **Note:** The client automatically stays in standby mode while Wi-Fi or Ethernet is connected. Disconnect Wi-Fi/Ethernet on your laptop to activate the USB proxy.

> this project started from... galaxy oneUI 9.0 error about usb tethering detection fail...

> first motive : android usb mode auto set on labtop

> second motive : auto connect tethering only usb plugin action

> now : usb proxing with plugin action


## tested environment

> on 0.1.0 release version
- ubuntu 26.04 + android
  - firefox browser
  - curl command
  - betterbird mail service
- macOS 27 golden gate + android
  - firefox browser
  - curl command
  - spotify music service
- windows 11 + android
  - firefox
- windows 11 + ios 26
  - chrome
  - tailscale VPN

## exec on your labtop

> download binary file before exec below command

### linux

> if your ios device can not connect with usb proxy, check is your linux already installed "usbmuxd" package.

> "usbmuxd" install command `sudo apt install -y usbmuxd`

``` bash
chmod +x ./usb-proxy-linux
sudo ./usb-proxy-linux
```

### mac

``` bash
## (libimobiledevice-tuils) package required only ios mobile, if your mobile is android, just exec binary
brew install libimobiledevice

xattr -cr ./usb-proxy-darwin-arm64
chmod +x ./usb-proxy-darwin-arm64
sudo ./usb-proxy-darwin-arm64
```

### window

```
## Itunes or Apple device application required only ios mobile, if your mobile is android, just exec binary
1. Install your phone's USB driver (for Android) or Apple Devices/iTunes in the same folder (for iOS).
2. Right-click `usb-proxy-windows-amd64.exe` and select **Run as administrator**.
```

---

## exec on your mobile

### iOS
1. Install **sing-box** (`sing-box MT` / `sing-box VT`) from the App Store.
2. Go to **Profiles → New Profile → Local** and paste the JSON below:

> singbox profile setting json
``` json
  {
  "log": {
    "level": "warn",
    "timestamp": false
  },
  "inbounds": [
    {
      "type": "tun",
      "tag": "tun-in",
      "address": [
        "172.19.0.1/30"
      ],
      "auto_route": false
    },
    {
      "type": "vless",
      "tag": "vless-in",
      "listen": "127.0.0.1",
      "listen_port": 7080,
      "users": [
        {
          "name": "usb-proxy",
          "uuid": "11111111-2222-3333-4444-555555555555"
        }
      ]
    }
  ],
  "outbounds": [
    {
      "type": "direct",
      "tag": "direct"
    }
  ],
  "route": {
    "final": "direct"
  }
}
```

3. Enable the profile on the **Dashboard** tab and turn on **Always On** in **Settings**.
4. Connect via USB and tap **Trust This Computer** if prompted.

### Android
1. Enable **USB debugging** in **Settings → Developer options**.
2. Connect via USB and approve the **Allow USB debugging** prompt.
3. The client automatically installs and starts the background relay app (`USB Relay`).

---

## register systemd for auto start

### linux
> enable systemd service with example file [./systemd-service-example]
> service file path will be [/etc/systemd/system/usb-proxy-client.service]
> binary file path will be [/var/lib/usb-proxy-client/usb-proxy-linux-amd64]

``` bash
## build binary
make -j build-all

## binary file copy to /var directory
sudo mkdir -p /var/lib/usb-proxy-client
sudo cp ./build_output/usb-proxy-linux-amd64 /var/lib/usb-proxy-client/usb-proxy-client


## service file copy to /etc/systemd directory
sudo cat ./systemd-service-example > /etc/systemd/system/usb-proxy-client.service

## start and enable trigger to proxy service
sudo systemctl daemon-reload
sudo systemctl status usb-proxy-client.service
sudo systemctl enable usb-proxy-client.service
sudo systemctl start usb-proxy-client.service
sudo systemctl status usb-proxy-client.service
```

> after `systemctl enable` command, proxy service auto start with you labtop boot


## build yourself

_build environment based on linux_

### build android embedding binary

> android wrapper for relay-server

```
  CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags="-s -w" -o android-wrapper/app/src/main/jniLibs/arm64-v8a/librelay.so ./cmd/relay-server
```

### build android APK

> make android application APK file with relay-server

```
  if [ ! -x /tmp/gradle-8.10.2/bin/gradle ]; then
    curl -fsSL https://services.gradle.org/distributions/gradle-8.10.2-bin.zip -o /tmp/gradle.zip;
    unzip -qo /tmp/gradle.zip -d /tmp;
  fi
  
  cd android-wrapper && ANDROID_HOME="$HOME/android-sdk" /tmp/gradle-8.10.2/bin/gradle :app:assembleDebug --no-daemon;
  cp android-wrapper/app/build/outputs/apk/debug/app-debug.apk assets/usb-relay.apk
```

### build laptop proxy client

> your labtop proxy client

> you need only this one binary need to use usb proxy

```
  go mod tidy
  CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags="-s -w" -o usb-proxy-linux-amd64 .
  ## or build for all os and architecture
  make -j build-all
```
