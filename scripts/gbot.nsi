!define APPNAME "GBot"
!define APPVERSION "0.0.0"
!define COMPANY "GBot"

; The connector version the installer pre-fills; read from the apps manifest
; by scripts/package-wails.sh so the two cannot drift.
!ifndef OC_VERSION
    !error "DOC_VERSION=<tag> is required (scripts/package-wails.sh passes it)"
!endif

; Solid LZMA: the bundle's Node and connector binaries barely compress under
; zlib; the compile takes minutes instead.
SetCompressor /SOLID lzma

Name "GBot"
OutFile "..\dist\gbot.exe"
InstallDir "$PROGRAMFILES64\GBot"
RequestExecutionLevel admin

!define MUI_ICON "..\cmd\gbot\icon.ico"
!define MUI_UNICON "..\cmd\gbot\icon.ico"
!include "MUI2.nsh"
!insertmacro MUI_PAGE_DIRECTORY
!insertmacro MUI_PAGE_INSTFILES
!insertmacro MUI_LANGUAGE "English"

Section "Install"
    ; Main binary -> $INSTDIR\gbot.exe
    SetOutPath "$INSTDIR"
    File "..\build\staging\gbot.exe"

    ; PortableGit tree: each subdirectory must get its own SetOutPath
    ; so File /r copies contents into the right install subdirectory.
    SetOutPath "$INSTDIR\bin"
    File /r "..\build\staging\bin\*.*"

    SetOutPath "$INSTDIR\usr"
    File /r "..\build\staging\usr\*.*"

    SetOutPath "$INSTDIR\mingw64"
    File /r "..\build\staging\mingw64\*.*"

    SetOutPath "$INSTDIR\etc"
    File /r "..\build\staging\etc\*.*"

    ; PortableGit's cmd/ directory (git.cmd, etc.) contains Windows CMD
    ; wrappers; gbot invokes bash.exe directly via bin/, so cmd/ is omitted.

    ; Plugins install to the user profile, not $INSTDIR: gbot scans
    ; %USERPROFILE%\.gbot\plugins. Mirror semantics — RMDir before each copy
    ; so files renamed or removed upstream never linger in the installed copy
    ; (matches the rm+cp install-plugin behavior on Linux). data/ is user
    ; data (OC data dir/secrets) and is never touched here.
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

    ; The connector ships beside node.exe in $INSTDIR\bin: only the elevated
    ; installer writes it, and the daemon resolves it through GBOT_BIN_DIR.
    SetOutPath "$INSTDIR\bin"
    File "..\build\staging\oc-cache\bin\open-connector\${OC_VERSION}\open-connector.exe"

    ; Start Menu shortcut — runs gbot.exe -d (Wails GUI mode)
    CreateDirectory "$SMPROGRAMS\GBot"
    CreateShortCut "$SMPROGRAMS\GBot\GBot.lnk" "$INSTDIR\gbot.exe" "-d" "$INSTDIR\gbot.exe" 0

    ; "Open GBot Here" context-menu entries from earlier installers: the
    ; windowsgui build never gets a console, so the TUI they meant to open
    ; cannot run. Nothing writes them anymore; clean up what remains.
    DeleteRegKey HKCU "Software\Classes\Directory\Background\shell\GBot"
    DeleteRegKey HKCU "Software\Classes\Directory\shell\GBot"

    ; Write PATH and GBOT_BASH_PATH to user environment (HKCU\Environment)
    EnVar::SetHKCU
    EnVar::AddValue "PATH" "$INSTDIR\bin"
    EnVar::AddValue "GBOT_BASH_PATH" "$INSTDIR\bin\bash.exe"
    ; Where the daemon finds the connector binary (service_binary.go's lookup).
    EnVar::AddValue "GBOT_BIN_DIR" "$INSTDIR\bin"
    SendMessage ${HWND_BROADCAST} ${WM_SETTINGCHANGE} 0 "STR:Environment" /TIMEOUT=5000

    ; Uninstaller
    WriteUninstaller "$INSTDIR\uninstall-gbot.exe"
    WriteRegStr HKLM "Software\Microsoft\Windows\CurrentVersion\Uninstall\GBot" "DisplayName" "GBot"
    WriteRegStr HKLM "Software\Microsoft\Windows\CurrentVersion\Uninstall\GBot" "UninstallString" "$INSTDIR\uninstall-gbot.exe"
    WriteRegStr HKLM "Software\Microsoft\Windows\CurrentVersion\Uninstall\GBot" "InstallLocation" "$INSTDIR"
SectionEnd

Section "Uninstall"
    ; Remove PATH entries
    EnVar::SetHKCU
    EnVar::DeleteValue "PATH" "$INSTDIR\bin"
    DeleteRegValue HKCU "Environment" "GBOT_BASH_PATH"
    DeleteRegValue HKCU "Environment" "GBOT_BIN_DIR"
    SendMessage ${HWND_BROADCAST} ${WM_SETTINGCHANGE} 0 "STR:Environment" /TIMEOUT=5000

    ; Remove files
    Delete "$INSTDIR\gbot.exe"
    RMDir /r "$INSTDIR\bin"
    RMDir /r "$INSTDIR\usr"
    RMDir /r "$INSTDIR\mingw64"
    RMDir /r "$INSTDIR\etc"

    ; Remove plugin code dirs only: plugins\data (OC data dir/secrets) and
    ; .gbot itself (settings/sessions live there) must survive the uninstall.
    RMDir /r "$PROFILE\.gbot\plugins\apps"
    RMDir /r "$PROFILE\.gbot\plugins\terminal"
    RMDir /r "$PROFILE\.gbot\plugins\browser"


    ; Remove shortcuts
    Delete "$SMPROGRAMS\GBot\GBot.lnk"
    RMDir "$SMPROGRAMS\GBot"

    ; Remove uninstaller + registry
    Delete "$INSTDIR\uninstall-gbot.exe"
    DeleteRegKey HKLM "Software\Microsoft\Windows\CurrentVersion\Uninstall\GBot"
SectionEnd
