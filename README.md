# island-link-pc

PC side of **Island Link**: a small Go helper that links the Island shell (Hyprland, CachyOS) to the phone app
[island-link-android](https://github.com/minhtriet199/island-link-android).

- Pairing by one-time QR, then one encrypted connection (TLS 1.3, pinned certificate) to the phone
- Phone notifications → normal desktop notifications (Island bubbles)
- Download mode: live progress on the phone, plus start, stop and "what happens after" from it
- Controls: music, volume, brightness, lock, sleep, restart, shut down (these go through Island)
- Remote: the PC screen live on the phone, used like a touchscreen (tap, double tap, drag, long press, pinch zoom,
  two-finger scroll), plus keyboard; buttons and keys through a virtual `/dev/uinput` device. The video is H.264 from
  the GPU (wf-recorder, VA-API, 20 fps): it runs only while Remote is open and only encodes when the screen changes
- To-do boards (`~/Documents/Todo`) and notes (`~/Documents/Notes`) synced with the phone, both ways
- Clipboard both ways, files from the phone into `~/Downloads/Island Link`
- `island-link-pc send [file…]` (or Send files to phone in Island) puts files in the phone's Downloads
- Find my phone: a button in Island makes the phone ring, even on silent (see `ring.go`)
- Terminal: one visible kitty window, mirrored on the phone. Off until you allow it in Island, fingerprint on every open
- Screen: the phone's screen in a local browser window (127.0.0.1 only), controlled with the mouse and keyboard
  (typing goes through the PC's input method, so Telex works). Closing the window ends the share
- `island-link-pc update-phone <app-release.apk>` offers a new phone app; the phone asks before installing
- Fitness: syncs the `fit` tracker's log (`~/Documents/Fitness/data`, or `$FIT_DIR`) with the phone both ways, and
  pushes PC-side changes while the phone is connected (see `fit.go`)

Light in the background (about 12 MB, no timers while idle); Island is the UI, under Settings → Phone Link.
Works on the same Wi-Fi, USB tethering or the phone's hotspot: the helper knocks (UDP 47801) on every network
the PC is on when it starts, wakes or joins a network, and the phone connects back to it, still checking the
pinned certificate. A phone that isn't linked also asks "where is the PC?" (a UDP broadcast on 47801) when the app
opens, on Try again, on joining Wi-Fi and on unlock; the helper answers with a knock, so a new address on either side
is found without waiting.

## In Island

<p>
  <img src="docs/screenshots/phone-link.png" width="300" alt="Phone Link page with a connected phone">
</p>

While the phone has a terminal open, the top bar shows this. Click it to close the window:

<img src="docs/screenshots/terminal-pill.png" width="243" alt="Phone is typing in kitty pill">

## Install

```sh
go build -o island-link-pc .
install -m 755 island-link-pc ~/.local/bin/island-link-pc
cp contrib/island-link.service ~/.config/systemd/user/
systemctl --user daemon-reload
systemctl --user enable --now island-link.service
```

Open TCP port 47800 and UDP port 47801 in your firewall. Needs `qrencode`, `playerctl`, `wl-clipboard`, `wireplumber`, `brightnessctl`, `kitty`.
Accented text in Remote also needs `wtype`. The Remote video needs `wf-recorder` with VA-API; the 0.6.0 package
can't use VA-API with ffmpeg 9, so build upstream with `contrib/wf-recorder-ffmpeg9.patch` into
`~/.local/lib/island-link/wf-recorder` (the helper uses that one when it's there).

## Testing with Island

Everything Island is subscribed to reacts to the phone, so a test helper must never share the real one's `ctl.sock`
or data folder: give it its own `XDG_RUNTIME_DIR` and `XDG_DATA_HOME`.
