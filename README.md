
# usb proxy client

this client is for usb tethering required device user

you may use mobile data with this client

## exec on your labtop

> download binary file before exec below command
> if your os is window, right click and 'exec with admin profile'

``` bash
chmod +x ./usb-proxy-*
sudo ./usb-proxy-*
```

## exec on your mobile

### on ios

ios device required to use 'singbox' for local proxy service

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
      "listen_port": 1080,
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

### on android

android device required usb debug option on your setting

when you active usb debug option, other setting exec on client automatly
