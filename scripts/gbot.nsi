!define APPNAME "GBot"
!define APPVERSION "0.0.0"
!define COMPANY "GBot"

; The connector the installer ships is read from the apps manifest by
; scripts/package-wails.sh so the two cannot drift: OC_VERSION is the release
; the bundle check names, OC_NAME is the file the uninstall removes.
!ifndef OC_VERSION
    !error "DOC_VERSION=<tag> is required (scripts/package-wails.sh passes it)"
!endif
!ifndef OC_NAME
    !error "DOC_NAME=<binary name> is required (scripts/package-wails.sh passes it)"
!endif

; Solid LZMA: the bundle's Node and connector binaries barely compress under
; zlib; the compile takes minutes instead.
SetCompressor /SOLID lzma

Name "GBot"
OutFile "..\dist\gbot.exe"
; Fixed per-user root — the same ~/.gbot make install writes on Linux. The
; installer owns bin\ and git\ under it; everything else there is user data.
; No directory page and no InstallDirRegKey, so $INSTDIR is always this.
InstallDir "$PROFILE\.gbot"
; No UAC: everything written lives under the user's profile or in HKCU.
RequestExecutionLevel user

!define MUI_ICON "..\cmd\gbot\icon.ico"
!define MUI_UNICON "..\cmd\gbot\icon.ico"
!include "MUI2.nsh"
!include "LogicLib.nsh"
!insertmacro MUI_PAGE_INSTFILES
!insertmacro MUI_LANGUAGE "English"

Section "Install"
    SetShellVarContext current

    ; bin\ is the only directory joined to PATH. The tools must not live under
    ; git\: that tree is the MSYS root, MSYS mounts its usr\bin on /bin, and a
    ; git\bin PATH entry collapses to /bin there — hiding node/rg from the
    ; non-login bash the bash tool runs.
    ;
    ; With autostart a daemon is almost always running, and Windows cannot
    ; overwrite a running exe — stop the task and kill the process before
    ; bin\ is written (the uninstaller does the same before its deletes, D11).
    ; Best-effort: each may fail when nothing is registered or running (a
    ; first install, Startup-shortcut fallback installs), and none of that is
    ; an install failure.
    ExecWait "schtasks /End /TN gbot-daemon"
    ExecWait "schtasks /Delete /TN gbot-daemon /F"
    ExecWait "taskkill /IM gbot.exe /F"
    SetOutPath "$INSTDIR\bin"
    File /r "..\build\staging\homebin\*.*"

    ; PortableGit tree: each subdirectory gets its own SetOutPath so File /r
    ; keeps the layout. Its cmd\ (git.cmd wrappers) is omitted: gbot runs
    ; bash.exe and git by full path.
    SetOutPath "$INSTDIR\git\bin"
    File /r "..\build\staging\git\bin\*.*"
    SetOutPath "$INSTDIR\git\usr"
    File /r "..\build\staging\git\usr\*.*"
    SetOutPath "$INSTDIR\git\mingw64"
    File /r "..\build\staging\git\mingw64\*.*"
    SetOutPath "$INSTDIR\git\etc"
    File /r "..\build\staging\git\etc\*.*"

    ; Plugins install to the user profile: gbot scans %USERPROFILE%\.gbot\plugins.
    ; Mirror semantics — RMDir before each copy so files renamed or removed
    ; upstream never linger (matches the rm+cp install-plugin on Linux). data/
    ; is user data (OC data dir/secrets) and is never touched here.
    CreateDirectory "$PROFILE\.gbot"
    CreateDirectory "$PROFILE\.gbot\plugins"
    RMDir /r "$PROFILE\.gbot\plugins\apps"
    SetOutPath "$PROFILE\.gbot\plugins\apps"
    File /r "..\build\staging\plugins\apps\*.*"
    RMDir /r "$PROFILE\.gbot\plugins\terminal"
    SetOutPath "$PROFILE\.gbot\plugins\terminal"
    File /r "..\build\staging\plugins\terminal\*.*"
    RMDir /r "$PROFILE\.gbot\plugins\browser"
    SetOutPath "$PROFILE\.gbot\plugins\browser"
    File /r "..\build\staging\plugins\browser\*.*"

    ; `gbot cua install` (D11): registers the per-user `gbot-daemon` logon
    ; task — RunLevel Limited, admin-free; on a register refusal it falls
    ; back to a Startup-folder shortcut — then starts the daemon and probes
    ; /cua. The windowsgui exe prints nothing to the installer's console, so
    ; the exit code is the only channel: always DetailPrint it, and on
    ; failure point at install.log. The daemon stays un-elevated (the UIPI
    ; model wants that): it cannot drive elevated (admin) windows. `%` in
    ; the profile path is inert — the task action is the exe itself in
    ; PowerShell single-quoted literals (pkg/cua RenderTaskCommand), no
    ; cmd.exe wrapper anywhere.
    ExecWait '"$INSTDIR\bin\gbot.exe" cua install' $1
    DetailPrint "cua: install exit code $1"
    DetailPrint "cua: the daemon runs un-elevated and cannot drive elevated (admin) windows"
    ${If} $1 != 0
        DetailPrint "cua: see $PROFILE\.gbot\plugins\data\cua\install.log"
        MessageBox MB_ICONEXCLAMATION "Cua engine setup failed (exit $1). See install.log in plugins\data\cua."
    ${EndIf}

    ; Start Menu shortcut — runs gbot.exe -d (Wails GUI mode)
    CreateDirectory "$SMPROGRAMS\GBot"
    CreateShortCut "$SMPROGRAMS\GBot\GBot.lnk" "$INSTDIR\bin\gbot.exe" "-d" "$INSTDIR\bin\gbot.exe" 0

    ; "Open GBot Here" context-menu entries from earlier installers: the
    ; windowsgui build never gets a console, so the TUI they meant to open
    ; cannot run. Nothing writes them anymore; clean up what remains.
    DeleteRegKey HKCU "Software\Classes\Directory\Background\shell\GBot"
    DeleteRegKey HKCU "Software\Classes\Directory\shell\GBot"

    ; User environment (HKCU\Environment). PATH gains exactly bin\.
    EnVar::SetHKCU
    ; Leftovers of the machine-wide installers, whose $INSTDIR default was
    ; $PROGRAMFILES64\GBot: its PATH entry and GBOT_BIN_DIR.
    EnVar::DeleteValue "PATH" "$PROGRAMFILES64\GBot\bin"
    EnVar::AddValue "PATH" "$INSTDIR\bin"
    ; SetValue, not AddValue: an upgraded machine still carries the old
    ; "C:\Program Files\GBot\bin\bash.exe" and AddValue would append to it.
    ; The daemon Stats the whole value (shell_windows.go), so "<old>;<new>"
    ; fails that check and the lookup drifts to WSL's bash.exe.
    EnVar::SetValue "GBOT_BASH_PATH" "$INSTDIR\git\bin\bash.exe"
    ; Retired: the daemon resolves ~/.gbot/bin/<name>.exe on its own.
    DeleteRegValue HKCU "Environment" "GBOT_BIN_DIR"
    SendMessage ${HWND_BROADCAST} ${WM_SETTINGCHANGE} 0 "STR:Environment" /TIMEOUT=5000

    ; The uninstaller sits with the rest of the program files, so the .gbot
    ; root stays identical to the Linux layout.
    WriteUninstaller "$INSTDIR\bin\uninstall-gbot.exe"
    WriteRegStr HKCU "Software\Microsoft\Windows\CurrentVersion\Uninstall\GBot" "DisplayName" "GBot"
    WriteRegStr HKCU "Software\Microsoft\Windows\CurrentVersion\Uninstall\GBot" "UninstallString" "$INSTDIR\bin\uninstall-gbot.exe"
    WriteRegStr HKCU "Software\Microsoft\Windows\CurrentVersion\Uninstall\GBot" "InstallLocation" "$INSTDIR"
SectionEnd

Section "Uninstall"
    SetShellVarContext current
    ; In uninstaller code NSIS derives $INSTDIR from the directory the
    ; uninstaller itself lies in — here bin\, one level below the root the
    ; installer used — so every path below would resolve to .gbot\bin\bin\…
    ; without this. Fixed root by design (no directory page), not a registry
    ; read: the key may be gone when bin\uninstall-gbot.exe is run directly.
    ; $PROFILE needs the shell-var context set on the line above.
    StrCpy $INSTDIR "$PROFILE\.gbot"
    EnVar::SetHKCU
    EnVar::DeleteValue "PATH" "$INSTDIR\bin"
    DeleteRegValue HKCU "Environment" "GBOT_BASH_PATH"
    DeleteRegValue HKCU "Environment" "GBOT_BIN_DIR"
    SendMessage ${HWND_BROADCAST} ${WM_SETTINGCHANGE} 0 "STR:Environment" /TIMEOUT=5000

    ; With autostart a daemon is almost always running, and Windows cannot
    ; delete a running exe — stop the task and kill the process before the
    ; bin\ deletes (D11). Best-effort: each may fail when nothing is
    ; registered or running (Startup-shortcut fallback installs, prior
    ; uninstall), and none of that is an uninstall failure.
    ExecWait "schtasks /End /TN gbot-daemon"
    ExecWait "schtasks /Delete /TN gbot-daemon /F"
    ExecWait "taskkill /IM gbot.exe /F"

    ; Program files only, by name: whatever else sits in bin\ — and everything
    ; else under .gbot (settings, sessions, plugins\data) — is the user's.
    ; node_modules goes whole: the installer shipped npm's tree there and that
    ; is also where a later "npm i -g" lands.
    Delete "$INSTDIR\bin\gbot.exe"
    Delete "$INSTDIR\bin\node.exe"
    Delete "$INSTDIR\bin\npm"
    Delete "$INSTDIR\bin\npm.cmd"
    Delete "$INSTDIR\bin\npx"
    Delete "$INSTDIR\bin\npx.cmd"
    Delete "$INSTDIR\bin\rg.exe"
    Delete "$INSTDIR\bin\${OC_NAME}.exe"
    Delete "$INSTDIR\bin\LICENSE"
    RMDir /r "$INSTDIR\bin\node_modules"
    RMDir /r "$INSTDIR\git"
    ; The uninstaller runs from a temp copy, so it can delete itself here.
    Delete "$INSTDIR\bin\uninstall-gbot.exe"
    ; Non-recursive: each goes only when nothing of the user's is left.
    RMDir "$INSTDIR\bin"
    RMDir "$INSTDIR"

    ; Plugin code dirs only: plugins\data and the rest of .gbot must survive.
    RMDir /r "$PROFILE\.gbot\plugins\apps"
    RMDir /r "$PROFILE\.gbot\plugins\terminal"
    RMDir /r "$PROFILE\.gbot\plugins\browser"

    Delete "$SMPROGRAMS\GBot\GBot.lnk"
    RMDir "$SMPROGRAMS\GBot"

    DeleteRegKey HKCU "Software\Microsoft\Windows\CurrentVersion\Uninstall\GBot"
SectionEnd
