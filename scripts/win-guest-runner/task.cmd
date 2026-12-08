@echo off
rem gbot-cua windows test loop, guest side (plan D14/0.1).
rem Registered as the per-user logon task gbot-test-runner; polls the host
rem share for a run pointer, claims it, runs its job.cmd in the run directory,
rem loops forever. All artefacts live in the run directory, so no stale
rem marker can satisfy a later poll.
rem Sleep is ping -n 6 (about 5 s): timeout /t needs console stdin, which a
rem scheduled task does not have, and would fail into a hot loop.
:loop
if not exist \\host.lan\Data\cua\run\job.cmd goto sleep
move /y \\host.lan\Data\cua\run\job.cmd "%USERPROFILE%\.gbot-test-runner\job.running" >nul 2>&1
if not exist "%USERPROFILE%\.gbot-test-runner\job.running" goto sleep
set /p RUNTS=<"%USERPROFILE%\.gbot-test-runner\job.running"
pushd \\host.lan\Data\cua\run\%RUNTS%
cmd /c job.cmd
popd
del "%USERPROFILE%\.gbot-test-runner\job.running" >nul 2>&1
:sleep
ping -n 6 127.0.0.1 >nul
goto loop
