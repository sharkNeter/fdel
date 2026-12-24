@echo off
rem One-click build script for fdel (pure Win32/NT Go project, CGO disabled).
rem Runs go vet + unit tests + builds fdel.exe in the project root directory.
setlocal
cd /d "%~dp0\.."

echo [1/3] Running go vet ...
go vet ./...
if errorlevel 1 goto :fail

echo [2/3] Running unit tests ...
go test -timeout 180s ./...
if errorlevel 1 goto :fail

echo [3/3] Building fdel.exe ...
set CGO_ENABLED=0
go build -trimpath -ldflags="-s -w" -o fdel.exe ./cmd/fdel
if errorlevel 1 goto :fail

echo.
echo Build succeeded: %cd%\fdel.exe
exit /b 0

:fail
echo.
echo Build failed. See error messages above.
exit /b 1
