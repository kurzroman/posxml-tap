@echo off
rem --- Hier anpassen: Port des Brokers = Adresse:Port des Hotelsystems ---
set ROUTE=0.0.0.0:9100=127.0.0.1:8097
rem --- SingleAmount live einfuegen; fuer rein transparenten Betrieb leer lassen ---
set OPTIONS=--single-amount

cd /d "%~dp0"
posxml-tap.exe --route %ROUTE% %OPTIONS%
pause
