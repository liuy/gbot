@echo off
rem gbot-cua windows test loop, guest-side installer (plan D14/0.1).
rem Copies task.cmd to %USERPROFILE%\.gbot-test-runner and registers the
rem per-user logon task gbot-test-runner with the D11 Register-ScheduledTask
rem shape (RunLevel Limited is admin-free; ExecutionTimeLimit Zero because the
rem default 72 h limit would kill the poller). Starts the task.
set RUNDIR=%USERPROFILE%\.gbot-test-runner
if not exist "%RUNDIR%" mkdir "%RUNDIR%"
copy /y "%~dp0task.cmd" "%RUNDIR%\task.cmd" >nul
if errorlevel 1 echo install-runner: FAILED to copy task.cmd from %~dp0 & exit /b 1
powershell -NoProfile -ExecutionPolicy Bypass -Command "$act = New-ScheduledTaskAction -Execute 'cmd.exe' -Argument '/c \"%RUNDIR%\task.cmd\"'; $u = $env:USERDOMAIN + '\' + $env:USERNAME; $trg = New-ScheduledTaskTrigger -AtLogOn -User $u; $set = New-ScheduledTaskSettingsSet -AllowStartIfOnBatteries -DontStopIfGoingOnBatteries -ExecutionTimeLimit ([TimeSpan]::Zero) -MultipleInstances IgnoreNew; Register-ScheduledTask -TaskName 'gbot-test-runner' -Action $act -Trigger $trg -Settings $set -RunLevel Limited -Force | Out-Null; Start-ScheduledTask -TaskName 'gbot-test-runner'; Write-Host ('install-runner: task state = ' + (Get-ScheduledTask -TaskName 'gbot-test-runner').State)"
if errorlevel 1 echo install-runner: FAILED to register scheduled task & exit /b 1
echo install-runner: ok
