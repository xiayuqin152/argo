# iOS Simulator

Use `argo-cli simulator --help` and `argo-cli context`. The workspace ID is the
positional argument of every simulator command. The iOS runtime lives on the
paired Mac; the development workspace can live on Linux.

1. `argo-cli simulator devices WORKSPACE_ID` lists only the current Mac user's
   iOS Simulators. Missing Xcode, runtime, devices and connection are reported
   with remedies. Argo never installs Xcode or a runtime automatically.
2. `argo-cli simulator connect WORKSPACE_ID --udid UDID` reserves and boots or
   attaches the exact device. An Agent call requests user approval. Use the
   returned approval ID until approved, then read `simulator status` to get
   `session.id`. One device belongs to one workspace/paired connection at a time.
3. `argo-cli simulator install WORKSPACE_ID --session SESSION --path /absolute/Mac/path/Example.app`
   requests approval and the Mac phone/file grants. The path is on the Mac,
   inside an authorized folder. The app must be built for iPhoneSimulator.
   Linux paths are not interpreted as Mac paths. The result includes bundleId.
4. `argo-cli simulator launch WORKSPACE_ID --session SESSION --bundle-id com.example.App`
   launches the app on the bound Simulator.
5. `argo-cli simulator input WORKSPACE_ID --session SESSION --kind tap --x 0.5 --y 0.5`
   uses normalized device coordinates. Swipe adds `--x2`, `--y2` and
   `--duration` (50–2000 ms). Text uses `--kind text --text 'Hello'`; direct
   text supports US keyboard characters, and rejects unsupported text before
   sending any key. Use the Simulator software keyboard for other languages.
   Buttons: `--kind button --button home|lock|keyboard|enter|backspace`.
6. `argo-cli simulator screenshot WORKSPACE_ID --session SESSION` returns PNG
   base64 plus width, height, session and UDID. Images are not persisted by Argo.
7. `argo-cli simulator disconnect WORKSPACE_ID --session SESSION` releases only
   Argo's lease and input client. It never shuts down or erases the device.

Agents may read and operate only their own workspace's bound session. Input,
launch and disconnect are write-own-ws; connecting and installing are
write-global and use Argo's existing approval cards. Read APIs are read, with
the same workspace identity check. There are no erase/delete/shutdown APIs.
After a Mac channel disconnect or replacement, old session IDs are invalid.
Refresh devices and reconnect; never retry input against an old frame.
