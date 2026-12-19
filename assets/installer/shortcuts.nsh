; TRACE and the isolated test installer share these per-user shortcut hooks.
; Silent updates preserve shortcut preferences. The first upgrade from a
; lowercase installation retargets existing shortcuts to the new spelling.
!include LogicLib.nsh
!include FileFunc.nsh

!ifndef TRACE_RUN_REGKEY
  !define TRACE_RUN_REGKEY "Software\Microsoft\Windows\CurrentVersion\Run"
!endif

Var TraceFirstInstall
Var TraceHadStartMenu
Var TraceCaseUpgrade

; Called after CloseApp, before SetOutPath makes the directory current.
; MoveFileW changes the NTFS spelling in place, without replacing a target.
!macro tracePrepareFiles
  StrCpy $TraceCaseUpgrade "0"
  !ifdef TRACE_BRAND_DIR
    ${If} $INSTDIR == "$LOCALAPPDATA\Programs\TRACE"
      StrCpy $INSTDIR "$LOCALAPPDATA\Programs\TRACE"
      FindFirst $0 $1 "$INSTDIR"
      FindClose $0
      ${If} $1 != ""
      ${AndIf} $1 S!= "TRACE"
        System::Call 'kernel32::MoveFileW(w "$LOCALAPPDATA\Programs\$1", w "$INSTDIR") i.r0'
        ${If} $0 == 0
          Abort "无法更新 TRACE 安装目录名称"
        ${EndIf}
        StrCpy $TraceCaseUpgrade "1"
      ${EndIf}
    ${EndIf}
  !endif
  FindFirst $0 $1 "$INSTDIR\TRACE.exe"
  FindClose $0
  ${If} $1 != ""
  ${AndIf} $1 S!= "TRACE.exe"
    System::Call 'kernel32::MoveFileW(w "$INSTDIR\$1", w "$INSTDIR\TRACE.exe") i.r0'
    ${If} $0 == 0
      Abort "无法更新 TRACE.exe 文件名"
    ${EndIf}
    StrCpy $TraceCaseUpgrade "1"
  ${EndIf}
  ClearErrors
!macroend

!macro customInit
  ; InstallDirRegKey (or /D=) has set $INSTDIR to an installed version's folder, if there is one.
  StrCpy $TraceFirstInstall "1"
  ${If} ${FileExists} "$INSTDIR\Uninstall.exe"
    StrCpy $TraceFirstInstall "0"
  ${EndIf}
  StrCpy $TraceHadStartMenu "0"
  ${If} ${FileExists} "$SMPROGRAMS\${TRACE_SHORTCUT}.lnk"
    StrCpy $TraceHadStartMenu "1"
  ${EndIf}
!macroend

; Replaces MyGo's unconditional CreateShortCut "$SMPROGRAMS\..." via tools/internal/nsiswrap.
!macro customStartMenuShortcut
  ${If} ${Silent}
    ${If} $TraceCaseUpgrade == "1"
    ${AndIf} $TraceHadStartMenu == "1"
    ${OrIf} $TraceFirstInstall == "1"
      SetOutPath "$INSTDIR"
      CreateShortCut "$SMPROGRAMS\${TRACE_SHORTCUT}.lnk" "$INSTDIR\TRACE.exe"
    ${EndIf}
  ${Else}
    ; Yes is the default on a first install and when the shortcut was already there.
    ${If} $TraceFirstInstall == "1"
    ${OrIf} $TraceHadStartMenu == "1"
      ${If} ${Cmd} `MessageBox MB_YESNO|MB_ICONQUESTION "是否在开始菜单创建 ${TRACE_SHORTCUT} 的快捷方式？" IDYES`
        SetOutPath "$INSTDIR"
        CreateShortCut "$SMPROGRAMS\${TRACE_SHORTCUT}.lnk" "$INSTDIR\TRACE.exe"
      ${Else}
        ${If} $TraceHadStartMenu == "1"
          Delete "$SMPROGRAMS\${TRACE_SHORTCUT}.lnk"
        ${EndIf}
      ${EndIf}
    ${Else}
      ${If} ${Cmd} `MessageBox MB_YESNO|MB_ICONQUESTION|MB_DEFBUTTON2 "是否在开始菜单创建 ${TRACE_SHORTCUT} 的快捷方式？" IDYES`
        SetOutPath "$INSTDIR"
        CreateShortCut "$SMPROGRAMS\${TRACE_SHORTCUT}.lnk" "$INSTDIR\TRACE.exe"
      ${EndIf}
    ${EndIf}
  ${EndIf}
!macroend

; At the end of the install.
!macro customInstall
  ${If} ${Silent}
    Push $R0
    Push $R1
    ${GetParameters} $R0
    ClearErrors
    ${GetOptions} $R0 "/NODESKTOP" $R1
    ${If} ${Errors}
      ${If} $TraceFirstInstall == "1"
        Call CreateDesktopShortcut
      ${ElseIf} $TraceCaseUpgrade == "1"
      ${AndIf} ${FileExists} "$DESKTOP\${TRACE_SHORTCUT}.lnk"
        Call CreateDesktopShortcut
      ${EndIf}
    ${EndIf}

    ClearErrors
    ${GetOptions} $R0 "/RELAUNCH" $R1
    ${IfNot} ${Errors}
      Exec '"$INSTDIR\TRACE.exe"'
    ${EndIf}
    Pop $R1
    Pop $R0
  ${EndIf}
!macroend

; During uninstall: remove only this channel's per-user Windows login autostart entry.
!macro customUnInstall
  ; Only the fixed package payload belongs to the installer. Never recurse
  ; into portable data, user files, or custom media under the install root.
  Delete "$INSTDIR\TRACE.exe"
  Delete "$INSTDIR\LICENSE"
  Delete "$INSTDIR\THIRD-PARTY-NOTICES.txt"
  Delete "$INSTDIR\.mygo-files"
  Delete "$INSTDIR\Uninstall.exe"
  !ifdef TRACE_AUTOSTART_VALUE
    DeleteRegValue HKCU "${TRACE_RUN_REGKEY}" "${TRACE_AUTOSTART_VALUE}"
    ClearErrors
  !endif
!macroend
