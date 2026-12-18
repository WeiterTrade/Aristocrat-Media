; Установщик Aristocrat Media (Inno Setup 6)
#ifndef VERSION
  #define VERSION "0.0.0"
#endif
[Setup]
AppId=AristocratMedia
AppName=Aristocrat Media
AppVersion={#VERSION}
AppPublisher=Aristocrat TEAM
DefaultDirName={autopf}\AristocratMedia
DefaultGroupName=Aristocrat Media
DisableProgramGroupPage=yes
PrivilegesRequired=admin
ArchitecturesAllowed=x64
ArchitecturesInstallIn64BitMode=x64
MinVersion=6.1sp1
OutputDir=..\out
OutputBaseFilename=AristocratMedia-Setup-{#VERSION}
SetupIconFile=app.ico
UninstallDisplayIcon={app}\app.ico
WizardStyle=modern
Compression=lzma2/max
SolidCompression=yes
CloseApplications=no

[Languages]
Name: "ru"; MessagesFile: "compiler:Languages\Russian.isl"

[Tasks]
Name: "autostart"; Description: "Запускать при входе в Windows"
Name: "desktopicon"; Description: "Создать ярлык на рабочем столе"

[Files]
Source: "..\dist\*"; DestDir: "{app}"; Flags: ignoreversion recursesubdirs

[Icons]
Name: "{autoprograms}\Aristocrat Media"; Filename: "{app}\AristocratMedia.exe"; IconFilename: "{app}\app.ico"
Name: "{autodesktop}\Aristocrat Media"; Filename: "{app}\AristocratMedia.exe"; IconFilename: "{app}\app.ico"; Tasks: desktopicon
; Не служба: диск Хранилища виден только вошедшему пользователю
Name: "{autostartup}\Aristocrat Media"; Filename: "{app}\AristocratMedia.exe"; Parameters: "-autostart"; IconFilename: "{app}\app.ico"; Tasks: autostart

[Run]
Filename: "{sys}\netsh.exe"; Parameters: "advfirewall firewall delete rule name=""Aristocrat Media"""; Flags: runhidden
Filename: "{sys}\netsh.exe"; Parameters: "advfirewall firewall add rule name=""Aristocrat Media"" dir=in action=allow protocol=TCP localport=8097 program=""{app}\AristocratMedia.exe"" profile=any"; Flags: runhidden
Filename: "{app}\AristocratMedia.exe"; Description: "Запустить и открыть настройки"; Flags: nowait postinstall runasoriginaluser

[UninstallRun]
Filename: "{sys}\taskkill.exe"; Parameters: "/F /T /IM AristocratMedia.exe"; Flags: runhidden; RunOnceId: "stop"
Filename: "{sys}\netsh.exe"; Parameters: "advfirewall firewall delete rule name=""Aristocrat Media"""; Flags: runhidden; RunOnceId: "fw"

[Code]
function PrepareToInstall(var NeedsRestart: Boolean): String;
var R: Integer;
begin
  Exec(ExpandConstant('{sys}\taskkill.exe'), '/F /T /IM AristocratMedia.exe', '', SW_HIDE, ewWaitUntilTerminated, R);
  Sleep(1000);
  Result := '';
end;
