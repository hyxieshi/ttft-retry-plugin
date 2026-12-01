@echo off
chcp 65001 >nul
setlocal

rem Usage: deploy.cmd [cpa-core-dir]
rem Default target is the EasyCLIProxyAPI install on this machine.
rem
rem The host loads a plugin DLL by file name + version suffix, so a new version
rem (v<version>.dll) hot-reloads without restarting the gateway. Keep the old
rem file untouched: the running process still maps it.

set "VERSION=0.2.2"

set "CORE=%~1"
if "%CORE%"=="" set "CORE=E:\tools\EasyCLIProxyAPI\EasyCLIProxyAPI-v0.3.59-Windows-amd64\cpa-core"

set "PLUGDIR=%CORE%\plugins\windows\amd64"
set "SRC=%~dp0build\ttft-retry-v%VERSION%.dll"

if not exist "%SRC%" (
  echo missing %SRC% - run build.cmd first
  exit /b 1
)
if not exist "%PLUGDIR%" (
  echo missing %PLUGDIR%
  exit /b 1
)

copy /y "%SRC%" "%PLUGDIR%\" >nul
if errorlevel 1 (
  echo copy failed - is the gateway holding the DLL? bump VERSION and rebuild instead
  exit /b 1
)

echo deployed to %PLUGDIR%\ttft-retry-v%VERSION%.dll
echo the host picks it up within ~5 seconds; drop older ttft-retry-v*.dll once the log shows the new version
exit /b 0
