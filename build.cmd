@echo off
chcp 65001 >nul
setlocal
cd /d "%~dp0"

rem Bump this together with pluginVersion in main.go.
set "VERSION=0.2.7"

set "CC=C:\msys64\ucrt64\bin\gcc.exe"
set "CGO_ENABLED=1"
set "CGO_CFLAGS=-O2 -march=x86-64"
set "PATH=C:\msys64\ucrt64\bin;%PATH%"

if not exist build mkdir build

go vet .
if errorlevel 1 goto :fail

go build -buildmode=c-shared -trimpath -ldflags "-s -w" -o "build\ttft-retry-v%VERSION%.dll" .
if errorlevel 1 goto :fail

echo.
echo built: build\ttft-retry-v%VERSION%.dll
exit /b 0

:fail
echo.
echo BUILD FAILED
exit /b 1
