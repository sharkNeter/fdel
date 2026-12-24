@echo off
rem One-click build script for fdel (pure Win32/NT Go project, CGO disabled).
rem Runs go vet + all tests (unit + Go E2E) + builds fdel.exe with embedded icon.
setlocal
cd /d "%~dp0\.."

echo [1/4] Running go vet ...
go vet ./...
if errorlevel 1 goto :fail

echo [2/4] Running unit and end-to-end tests ...
go test -timeout 300s ./...
if errorlevel 1 goto :fail

echo [3/4] Building fdel.exe ...
set CGO_ENABLED=0
go build -trimpath -ldflags="-s -w" -o fdel.exe ./cli
if errorlevel 1 goto :fail

echo [4/4] Embedding application icon ...
go run ./tools/genicon -ico assets/fdel.ico -exe fdel.exe
if errorlevel 1 goto :fail

echo.
echo Build succeeded: %cd%\fdel.exe
exit /b 0

:fail
echo.
echo Build failed. See error messages above.
exit /b 1
