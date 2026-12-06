@echo off
rem Opens the inverter data viewer. Normally just double-click portable\MXG.exe instead (built by scripts\build.ps1):
rem it opens the page by itself, keeps adb, data\ and mxg.ini in its own folder and exits 5 min after the page is closed.
rem This file only starts it, or the old project build if there is no portable folder yet.
if exist "%~dp0portable\MXG.exe" (start "" "%~dp0portable\MXG.exe" & exit /b 0)
rem old layout: agent\build\mxgview.exe finds platform-tools\ and box.txt in this folder itself, data goes to data\
if exist "%~dp0agent\build\mxgview.exe" (start "" "%~dp0agent\build\mxgview.exe" & exit /b 0)
echo Viewer not built: run  powershell -File scripts\build.ps1
pause
