[Setup]
AppName=DonateOverlay
AppVersion=1.0
DefaultDirName={localappdata}\Programs\DonateOverlay
DefaultGroupName=DonateOverlay
OutputBaseFilename=DonateOverlaySetup
Compression=lzma2
SolidCompression=yes
PrivilegesRequired=lowest
SetupIconFile=icon.ico
UninstallDisplayIcon={app}\DonateOverlay.exe

[Files]
Source: "..\DonateOverlay.exe"; DestDir: "{app}"; Flags: ignoreversion
Source: "tts\*"; DestDir: "{app}\tts"; Flags: ignoreversion recursesubdirs createallsubdirs

[Icons]
Name: "{group}\DonateOverlay"; Filename: "{app}\DonateOverlay.exe"
Name: "{autodesktop}\DonateOverlay"; Filename: "{app}\DonateOverlay.exe"

[Run]
Filename: "{app}\DonateOverlay.exe"; Description: "Запустить DonateOverlay"; Flags: nowait postinstall skipifsilent
