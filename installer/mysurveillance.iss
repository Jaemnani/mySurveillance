; mySurveillance setup wizard. Build with scripts\build-installer.ps1
; (this file must stay UTF-8 with BOM so the Korean text compiles correctly).
#ifndef AppVersion
  #define AppVersion "0.0.0"
#endif
#ifndef ExeDir
  #define ExeDir "..\dist\installer"
#endif
#define AppName "mySurveillance"
#define Exe "mysurveillance.exe"

[Setup]
AppId={{6C0B6E0B-3C2B-4E57-9C55-3B1E0A7C5D21}
AppName={#AppName}
AppVersion={#AppVersion}
AppPublisher=mySurveillance
DefaultDirName={autopf}\{#AppName}
DefaultGroupName={#AppName}
DisableProgramGroupPage=yes
DisableDirPage=auto
PrivilegesRequired=admin
ArchitecturesAllowed=x64compatible
ArchitecturesInstallIn64BitMode=x64compatible
OutputDir=..\dist
OutputBaseFilename=mySurveillance-Setup-{#AppVersion}
Compression=lzma2
SolidCompression=yes
WizardStyle=modern
UninstallDisplayIcon={app}\{#Exe}
CloseApplications=no

[Languages]
Name: "ko"; MessagesFile: "compiler:Languages\Korean.isl"
Name: "en"; MessagesFile: "compiler:Default.isl"

[CustomMessages]
ko.TaskService=컴퓨터가 켜지면 자동으로 녹화 시작 (권장)
en.TaskService=Start recording automatically when the computer starts (recommended)
ko.TaskFirewall=같은 Wi-Fi의 휴대폰·다른 PC에서 접속 허용 (Windows 방화벽, 개인 네트워크만)
en.TaskFirewall=Allow phones and PCs on the same Wi-Fi to connect (Windows Firewall, private networks only)
ko.TaskDesktop=바탕 화면에 바로 가기 만들기
en.TaskDesktop=Create a desktop shortcut
ko.GroupRun=실행:
en.GroupRun=Running:
ko.GroupShortcut=바로 가기:
en.GroupShortcut=Shortcuts:
ko.StatusService=자동 시작을 등록하고 녹화를 시작하는 중...
en.StatusService=Registering autostart and starting the recorder...
ko.StatusFirewall=방화벽 규칙을 추가하는 중...
en.StatusFirewall=Adding the firewall rule...
ko.StatusStop=실행 중인 mySurveillance를 멈추는 중...
en.StatusStop=Stopping the running mySurveillance...
ko.RunOpen=mySurveillance 화면 열기
en.RunOpen=Open mySurveillance
ko.RunPassword=처음 로그인할 비밀번호 보기
en.RunPassword=Show the password for the first login
ko.IconOpen=mySurveillance
en.IconOpen=mySurveillance
ko.IconStart=mySurveillance 녹화 시작 (수동)
en.IconStart=Start mySurveillance recording (manual)
ko.AskDeleteData=녹화 영상과 설정도 모두 삭제할까요?%n%n"아니요"를 누르면 그대로 남겨 두어, 다시 설치했을 때 이어서 쓸 수 있습니다.
en.AskDeleteData=Also delete all recordings and settings?%n%nChoose No to keep them for a later reinstall.

[Tasks]
Name: "service"; Description: "{cm:TaskService}"; GroupDescription: "{cm:GroupRun}"
Name: "firewall"; Description: "{cm:TaskFirewall}"; GroupDescription: "{cm:GroupRun}"
Name: "desktopicon"; Description: "{cm:TaskDesktop}"; GroupDescription: "{cm:GroupShortcut}"

[Files]
Source: "{#ExeDir}\{#Exe}"; DestDir: "{app}"; Flags: ignoreversion
#ifexist "..\third_party\cloudflared\cloudflared.exe"
; Cloudflare tunnel client for remote access (Apache-2.0)
Source: "..\third_party\cloudflared\cloudflared.exe"; DestDir: "{app}"; Flags: ignoreversion
#endif

[Icons]
Name: "{group}\{cm:IconOpen}"; Filename: "{app}\{#Exe}"; Parameters: "open"; Flags: runminimized
Name: "{group}\{cm:IconStart}"; Filename: "{app}\{#Exe}"; Parameters: "run --background"; Flags: runminimized
Name: "{autodesktop}\{cm:IconOpen}"; Filename: "{app}\{#Exe}"; Parameters: "open"; Flags: runminimized; Tasks: desktopicon

[Run]
Filename: "{app}\{#Exe}"; Parameters: "install"; StatusMsg: "{cm:StatusService}"; Flags: runhidden; Tasks: service
Filename: "{sys}\netsh.exe"; Parameters: "advfirewall firewall delete rule name=""{#AppName}"""; Flags: runhidden; Tasks: firewall
Filename: "{sys}\netsh.exe"; Parameters: "advfirewall firewall add rule name=""{#AppName}"" dir=in action=allow program=""{app}\{#Exe}"" profile=private enable=yes"; StatusMsg: "{cm:StatusFirewall}"; Flags: runhidden; Tasks: firewall
Filename: "{app}\{#Exe}"; Parameters: "open"; Description: "{cm:RunOpen}"; Flags: postinstall nowait skipifsilent runhidden runasoriginaluser; Check: ServerReady
Filename: "{sys}\notepad.exe"; Parameters: """{commonappdata}\{#AppName}\initial-password.txt"""; Description: "{cm:RunPassword}"; Flags: postinstall nowait skipifsilent runasoriginaluser; Check: HasInitialPassword

[UninstallRun]
Filename: "{app}\{#Exe}"; Parameters: "uninstall"; Flags: runhidden; RunOnceId: "svc"
Filename: "{sys}\taskkill.exe"; Parameters: "/F /IM {#Exe}"; Flags: runhidden; RunOnceId: "kill"
Filename: "{sys}\netsh.exe"; Parameters: "advfirewall firewall delete rule name=""{#AppName}"""; Flags: runhidden; RunOnceId: "fw"

[Code]
function DataDir: String;
begin
  Result := ExpandConstant('{commonappdata}\{#AppName}');
end;

// Stops whatever copy is running (an older install's service, or one started
// by hand) so the program file can be replaced and the port is free.
function PrepareToInstall(var NeedsRestart: Boolean): String;
var
  rc: Integer;
  old: String;
begin
  Result := '';
  WizardForm.PreparingLabel.Caption := CustomMessage('StatusStop');
  old := ExpandConstant('{app}\{#Exe}');
  if FileExists(old) then
    Exec(old, 'uninstall', '', SW_HIDE, ewWaitUntilTerminated, rc);
  Exec(ExpandConstant('{sys}\taskkill.exe'), '/F /IM {#Exe}', '', SW_HIDE, ewWaitUntilTerminated, rc);
  Sleep(1000);
end;

// The service writes its settings on first start; wait a moment for it.
function ServerReady: Boolean;
var
  i: Integer;
begin
  if WizardIsTaskSelected('service') then
    for i := 1 to 20 do
    begin
      if FileExists(DataDir + '\config.json') then
        Break;
      Sleep(250);
    end;
  Result := WizardIsTaskSelected('service');
end;

function HasInitialPassword: Boolean;
begin
  ServerReady;
  Result := FileExists(DataDir + '\initial-password.txt');
end;

procedure CurUninstallStepChanged(CurUninstallStep: TUninstallStep);
begin
  if CurUninstallStep = usPostUninstall then
    if DirExists(DataDir) then
      if SuppressibleMsgBox(CustomMessage('AskDeleteData'), mbConfirmation, MB_YESNO or MB_DEFBUTTON2, IDNO) = IDYES then
        DelTree(DataDir, True, True, True);
end;
