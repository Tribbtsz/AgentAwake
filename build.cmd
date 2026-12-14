@echo off
rem Build the single executable: awake.exe
rem Usage: build.cmd [version]   e.g. build.cmd v0.1.0
rem
rem awake.exe is both the CLI and the tray app:
rem   awake <command>  -> console mode (stdout + exit code)
rem   awake            -> tray + panel (no args; double-click runs this)
rem
rem IMPORTANT: keep the console subsystem; do NOT add -H=windowsgui.
rem A GUI-subsystem binary returns immediately under a bare PowerShell call,
rem so agents would get no output and no exit code. The console window shown
rem on double-click is released by the program itself (FreeConsole).
setlocal
cd /d "%~dp0cmd\awake"
set LDFLAGS=-s -w
if not "%~1"=="" set LDFLAGS=%LDFLAGS% -X main.version=%~1
go build -trimpath -ldflags "%LDFLAGS%" -o ..\..\awake.exe .
if errorlevel 1 (
  echo Build failed. If awake.exe is running, quit the tray or run: awake stop
  exit /b 1
)
echo Built awake.exe
