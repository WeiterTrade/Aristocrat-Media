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
DisableWelcomePage=no
WizardImageFile=wizard-164.bmp,wizard-192.bmp,wizard-246.bmp,wizard-328.bmp
WizardSmallImageFile=small-55.bmp,small-64.bmp,small-83.bmp,small-110.bmp
WizardImageStretch=yes
Compression=lzma2/max
SolidCompression=yes
CloseApplications=no

[Languages]
Name: "ru"; MessagesFile: "compiler:Languages\Russian.isl"

[Messages]
WelcomeLabel1=Добро пожаловать в Aristocrat Media
WelcomeLabel2=Aristocrat Media — медиасервер Aristocrat TEAM.%n%n• Фильмы не пропадают, если файл временно недоступен%n• Описания, постеры и фото актёров читаются из папки фильма%n• Перенос пользователей и истории из Jellyfin%n• Работает рядом со старым Jellyfin, ничего в нём не меняет

[Tasks]
Name: "autostart"; Description: "Запускать вместе с Windows"; GroupDescription: "Запуск:"
Name: "autostart\tray"; Description: "Сразу сворачивать в трей, без окна"
Name: "startmenu"; Description: "Добавить ярлык в меню «Пуск»"; GroupDescription: "Ярлыки:"
Name: "desktopicon"; Description: "Создать ярлык на рабочем столе"; GroupDescription: "Ярлыки:"

[Files]
Source: "..\dist\*"; DestDir: "{app}"; Flags: ignoreversion recursesubdirs

[InstallDelete]
; автозапуск прежних версий был ярлыком
Type: files; Name: "{commonstartup}\Aristocrat Media.lnk"

[Icons]
Name: "{autoprograms}\Aristocrat Media"; Filename: "{app}\AristocratMedia.exe"; IconFilename: "{app}\app.ico"; Tasks: startmenu
Name: "{autodesktop}\Aristocrat Media"; Filename: "{app}\AristocratMedia.exe"; IconFilename: "{app}\app.ico"; Tasks: desktopicon

[Run]
; Правило на программу, а не на порт: порт можно сменить, и серверов может быть несколько
Filename: "{sys}\netsh.exe"; Parameters: "advfirewall firewall delete rule name=""Aristocrat Media"""; Flags: runhidden
Filename: "{sys}\netsh.exe"; Parameters: "advfirewall firewall add rule name=""Aristocrat Media"" dir=in action=allow protocol=TCP program=""{app}\AristocratMedia.exe"" profile=any"; Flags: runhidden
; Не служба: диск Хранилища виден только вошедшему пользователю. Настройка пишется для него же
Filename: "{app}\AristocratMedia.exe"; Parameters: "-set-autostart on"; Flags: runasoriginaluser; Tasks: autostart\tray
Filename: "{app}\AristocratMedia.exe"; Parameters: "-set-autostart window"; Flags: runasoriginaluser; Tasks: autostart and not autostart\tray
Filename: "{app}\AristocratMedia.exe"; Parameters: "-set-autostart off"; Flags: runasoriginaluser; Tasks: not autostart
Filename: "{app}\AristocratMedia.exe"; Description: "Запустить Aristocrat Media"; Flags: nowait postinstall runasoriginaluser

[UninstallRun]
Filename: "{app}\AristocratMedia.exe"; Parameters: "-quit"; RunOnceId: "quit"
Filename: "{app}\AristocratMedia.exe"; Parameters: "-set-autostart off"; RunOnceId: "auto"
Filename: "{sys}\taskkill.exe"; Parameters: "/F /T /IM AristocratMedia.exe"; Flags: runhidden; RunOnceId: "stop"
Filename: "{sys}\netsh.exe"; Parameters: "advfirewall firewall delete rule name=""Aristocrat Media"""; Flags: runhidden; RunOnceId: "fw"

[Code]
function PrepareToInstall(var NeedsRestart: Boolean): String;
var R: Integer;
begin
  { Сначала просим программу остановиться самой, чтобы сохранилась история просмотра }
  if FileExists(ExpandConstant('{app}\AristocratMedia.exe')) then
    ExecAsOriginalUser(ExpandConstant('{app}\AristocratMedia.exe'), '-quit', '', SW_HIDE, ewWaitUntilTerminated, R);
  Exec(ExpandConstant('{sys}\taskkill.exe'), '/F /T /IM AristocratMedia.exe', '', SW_HIDE, ewWaitUntilTerminated, R);
  Sleep(1000);
  Result := '';
end;
