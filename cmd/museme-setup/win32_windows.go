//go:build windows

package main

// Raw Win32 plumbing, stdlib only (syscall + unsafe). Everything is
// SID-based: no localized account/group names anywhere (French Windows
// has no "Administrators" or "Users" group name).

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"unsafe"
)

var (
	kernel32 = syscall.NewLazyDLL("kernel32.dll")
	advapi32 = syscall.NewLazyDLL("advapi32.dll")
	netapi32 = syscall.NewLazyDLL("netapi32.dll")
	shell32  = syscall.NewLazyDLL("shell32.dll")
	ole32    = syscall.NewLazyDLL("ole32.dll")
	oleaut32 = syscall.NewLazyDLL("oleaut32.dll")
	ntdll    = syscall.NewLazyDLL("ntdll.dll")
	user32   = syscall.NewLazyDLL("user32.dll")
	gdi32    = syscall.NewLazyDLL("gdi32.dll")

	procGetCurrentProcess   = kernel32.NewProc("GetCurrentProcess")
	procCloseHandle         = kernel32.NewProc("CloseHandle")
	procLocalFree           = kernel32.NewProc("LocalFree")
	procGetComputerNameW    = kernel32.NewProc("GetComputerNameW")
	procCreateToolhelp      = kernel32.NewProc("CreateToolhelp32Snapshot")
	procProcess32FirstW     = kernel32.NewProc("Process32FirstW")
	procProcess32NextW      = kernel32.NewProc("Process32NextW")
	procOpenProcess         = kernel32.NewProc("OpenProcess")
	procTerminateProcess    = kernel32.NewProc("TerminateProcess")
	procQueryFullImageNameW = kernel32.NewProc("QueryFullProcessImageNameW")
	procMoveFileExW         = kernel32.NewProc("MoveFileExW")
	procWaitForSingleObject = kernel32.NewProc("WaitForSingleObject")
	procGetExitCodeProcess  = kernel32.NewProc("GetExitCodeProcess")

	procOpenProcessToken    = advapi32.NewProc("OpenProcessToken")
	procGetTokenInformation = advapi32.NewProc("GetTokenInformation")
	procConvertSidToStringW = advapi32.NewProc("ConvertSidToStringSidW")
	procConvertStringToSDW  = advapi32.NewProc("ConvertStringSecurityDescriptorToSecurityDescriptorW")
	procGetSecurityDescDacl = advapi32.NewProc("GetSecurityDescriptorDacl")
	procSetNamedSecurityW   = advapi32.NewProc("SetNamedSecurityInfoW")
	procLookupAccountNameW  = advapi32.NewProc("LookupAccountNameW")
	procLookupAccountSidW   = advapi32.NewProc("LookupAccountSidW")

	procNetUserAdd             = netapi32.NewProc("NetUserAdd")
	procNetUserSetInfo         = netapi32.NewProc("NetUserSetInfo")
	procNetUserGetInfo         = netapi32.NewProc("NetUserGetInfo")
	procNetUserDel             = netapi32.NewProc("NetUserDel")
	procNetApiBufferFree       = netapi32.NewProc("NetApiBufferFree")
	procNetLocalGroupAddMember = netapi32.NewProc("NetLocalGroupAddMembers")
	procNetLocalGroupDelMember = netapi32.NewProc("NetLocalGroupDelMembers")

	procShellExecuteW = shell32.NewProc("ShellExecuteW")

	procCoInitializeEx   = ole32.NewProc("CoInitializeEx")
	procCoUninitialize   = ole32.NewProc("CoUninitialize")
	procCoCreateInstance = ole32.NewProc("CoCreateInstance")

	procSysAllocString = oleaut32.NewProc("SysAllocString")
	procSysFreeString  = oleaut32.NewProc("SysFreeString")
	procSysStringLen   = oleaut32.NewProc("SysStringLen")
	procVariantClear   = oleaut32.NewProc("VariantClear")

	procRtlGetVersion = ntdll.NewProc("RtlGetVersion")
)

func wstr(s string) *uint16 {
	p, _ := syscall.UTF16PtrFromString(s)
	return p
}

func utf16Str(p *uint16) string {
	if p == nil {
		return ""
	}
	var buf []uint16
	for i := 0; ; i++ {
		c := *(*uint16)(unsafe.Add(unsafe.Pointer(p), i*2))
		if c == 0 {
			break
		}
		buf = append(buf, c)
	}
	return syscall.UTF16ToString(buf)
}

func hiddenAttr() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{HideWindow: true, CreationFlags: 0x08000000}
}

// runHidden runs a command without a window, returning combined output.
func runHidden(name string, args ...string) (string, error) {
	cmd := exec.Command(name, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{
		HideWindow:    true,
		CreationFlags: 0x08000000, // CREATE_NO_WINDOW
	}
	out, err := cmd.CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

// --- identity / elevation ------------------------------------------------------

const (
	tokenQuery          = 0x0008
	tokenElevationClass = 20
	tokenUserClass      = 1
)

// isElevated reports whether this process token is elevated (admin).
func isElevated() bool {
	proc, _, _ := procGetCurrentProcess.Call()
	var token uintptr
	r, _, _ := procOpenProcessToken.Call(proc, tokenQuery, uintptr(unsafe.Pointer(&token)))
	if r == 0 {
		return false
	}
	defer procCloseHandle.Call(token)
	var elevation uint32
	var retLen uint32
	r, _, _ = procGetTokenInformation.Call(token, tokenElevationClass,
		uintptr(unsafe.Pointer(&elevation)), 4, uintptr(unsafe.Pointer(&retLen)))
	return r != 0 && elevation != 0
}

// currentUserSID returns the SID string of the process token user.
func currentUserSID() (string, error) {
	proc, _, _ := procGetCurrentProcess.Call()
	var token uintptr
	r, _, _ := procOpenProcessToken.Call(proc, tokenQuery, uintptr(unsafe.Pointer(&token)))
	if r == 0 {
		return "", fmt.Errorf("OpenProcessToken failed")
	}
	defer procCloseHandle.Call(token)
	buf := make([]byte, 512)
	var retLen uint32
	r, _, _ = procGetTokenInformation.Call(token, tokenUserClass,
		uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)), uintptr(unsafe.Pointer(&retLen)))
	if r == 0 {
		return "", fmt.Errorf("GetTokenInformation(TokenUser) failed")
	}
	// TOKEN_USER { SID_AND_ATTRIBUTES { PSID Sid; DWORD Attributes } }
	sidPtr := *(*uintptr)(unsafe.Pointer(&buf[0]))
	return sidToString(sidPtr)
}

func sidToString(sid uintptr) (string, error) {
	var str *uint16
	r, _, _ := procConvertSidToStringW.Call(sid, uintptr(unsafe.Pointer(&str)))
	if r == 0 || str == nil {
		return "", fmt.Errorf("ConvertSidToStringSid failed")
	}
	defer procLocalFree.Call(uintptr(unsafe.Pointer(str)))
	return utf16Str(str), nil
}

// lookupSID resolves an account name (local) to its SID string.
func lookupSID(name string) (string, error) {
	sid := make([]byte, 256)
	sidLen := uint32(len(sid))
	domain := make([]uint16, 256)
	domainLen := uint32(len(domain))
	var use uint32
	r, _, _ := procLookupAccountNameW.Call(0, uintptr(unsafe.Pointer(wstr(name))),
		uintptr(unsafe.Pointer(&sid[0])), uintptr(unsafe.Pointer(&sidLen)),
		uintptr(unsafe.Pointer(&domain[0])), uintptr(unsafe.Pointer(&domainLen)),
		uintptr(unsafe.Pointer(&use)))
	if r == 0 {
		return "", fmt.Errorf("LookupAccountName(%s) failed", name)
	}
	return sidToString(uintptr(unsafe.Pointer(&sid[0])))
}

// lookupNameBySID resolves a SID string to "DOMAIN\name" (for display
// and for APIs that need a name; never hardcoded/localized).
func lookupNameBySID(sidStr string) (string, error) {
	// Convert string SID -> binary SID via advapi32.
	procConvertStringSid := advapi32.NewProc("ConvertStringSidToSidW")
	var sid uintptr
	r, _, _ := procConvertStringSid.Call(uintptr(unsafe.Pointer(wstr(sidStr))),
		uintptr(unsafe.Pointer(&sid)))
	if r == 0 || sid == 0 {
		return "", fmt.Errorf("ConvertStringSidToSid(%s) failed", sidStr)
	}
	defer procLocalFree.Call(sid)
	name := make([]uint16, 256)
	nameLen := uint32(len(name))
	domain := make([]uint16, 256)
	domainLen := uint32(len(domain))
	var use uint32
	r, _, _ = procLookupAccountSidW.Call(0, sid,
		uintptr(unsafe.Pointer(&name[0])), uintptr(unsafe.Pointer(&nameLen)),
		uintptr(unsafe.Pointer(&domain[0])), uintptr(unsafe.Pointer(&domainLen)),
		uintptr(unsafe.Pointer(&use)))
	if r == 0 {
		return "", fmt.Errorf("LookupAccountSid(%s) failed", sidStr)
	}
	n := syscall.UTF16ToString(name[:nameLen])
	d := syscall.UTF16ToString(domain[:domainLen])
	if d != "" {
		return d + `\` + n, nil
	}
	return n, nil
}

func computerName() string {
	buf := make([]uint16, 64)
	size := uint32(len(buf))
	r, _, _ := procGetComputerNameW.Call(uintptr(unsafe.Pointer(&buf[0])),
		uintptr(unsafe.Pointer(&size)))
	if r == 0 {
		if v := os.Getenv("COMPUTERNAME"); v != "" {
			return v
		}
		return "."
	}
	return syscall.UTF16ToString(buf[:size])
}

// windowsVersion via RtlGetVersion (not subject to compatibility shims).
func windowsVersion() (major, build uint32) {
	type osVersionInfoEx struct {
		size         uint32
		major        uint32
		minor        uint32
		build        uint32
		platformID   uint32
		csd          [128]uint16
		serviceMajor uint16
		serviceMinor uint16
		suiteMask    uint16
		productType  byte
		reserved     byte
	}
	var v osVersionInfoEx
	v.size = uint32(unsafe.Sizeof(v))
	r, _, _ := procRtlGetVersion.Call(uintptr(unsafe.Pointer(&v)))
	if r != 0 {
		return 0, 0
	}
	return v.major, v.build
}

// relaunchElevated relaunches this exe via ShellExecute "runas" (UAC),
// preserving the installing user's identity in arguments (the elevated
// process may run as a different admin account, but the tray/workspace
// belong to the user who launched setup). Returns the child exit code
// when wait is true (silent mode), else -1 after successful launch.
func relaunchElevated(opts Options, wait bool) (int, error) {
	exe, err := os.Executable()
	if err != nil {
		return -1, err
	}
	// Capture pre-elevation identity if not already supplied.
	if opts.InstallUserSID == "" {
		if sid, err := currentUserSID(); err == nil {
			opts.InstallUserSID = sid
		}
	}
	if opts.InstallUserHome == "" {
		if home, err := os.UserHomeDir(); err == nil {
			opts.InstallUserHome = home
		}
	}
	args := buildRelaunchArgs(opts)
	// ShellExecuteExW so we can wait in silent mode.
	type shellExecuteInfo struct {
		cbSize        uint32
		fMask         uint32
		hwnd          uintptr
		verb          *uint16
		file          *uint16
		params        *uint16
		dir           *uint16
		show          int32
		instApp       uintptr
		idList        uintptr
		class         *uint16
		classKey      uintptr
		hotKey        uint32
		iconOrMonitor uintptr
		process       uintptr
	}
	const seeMaskNoCloseProcess = 0x00000040
	info := shellExecuteInfo{
		verb:   wstr("runas"),
		file:   wstr(exe),
		params: wstr(args),
		show:   1, // SW_SHOWNORMAL
	}
	if wait {
		info.fMask = seeMaskNoCloseProcess
	}
	info.cbSize = uint32(unsafe.Sizeof(info))
	procShellExecuteExW := shell32.NewProc("ShellExecuteExW")
	r, _, callErr := procShellExecuteExW.Call(uintptr(unsafe.Pointer(&info)))
	if r == 0 {
		return -1, fmt.Errorf("UAC elevation was declined or failed (%v). Right-click Setup and choose 'Run as administrator', or sign in with an admin account.", callErr)
	}
	if !wait {
		return -1, nil
	}
	if info.process == 0 {
		return -1, fmt.Errorf("elevated process handle unavailable")
	}
	defer procCloseHandle.Call(info.process)
	procWaitForSingleObject.Call(info.process, 0xFFFFFFFF)
	var code uint32
	procGetExitCodeProcess.Call(info.process, uintptr(unsafe.Pointer(&code)))
	return int(code), nil
}

func buildRelaunchArgs(opts Options) string {
	var parts []string
	add := func(s string) { parts = append(parts, quoteArg(s)) }
	if opts.Uninstall {
		add("-uninstall")
	}
	if opts.Silent {
		add("-silent")
	}
	if !opts.KeepData {
		add("-keep-data=false")
	}
	if opts.RemoveUser {
		add("-remove-user")
	}
	if opts.Workspace != "" {
		add("-workspace")
		add(opts.Workspace)
	}
	if opts.InstallUserSID != "" {
		add("-install-user-sid=" + opts.InstallUserSID)
	}
	if opts.InstallUserHome != "" {
		add("-install-user-home=" + opts.InstallUserHome)
	}
	add("-elevated-attempt")
	return strings.Join(parts, " ")
}

func quoteArg(s string) string {
	if s == "" {
		return `""`
	}
	if !strings.ContainsAny(s, " \t\"") {
		return s
	}
	return `"` + strings.ReplaceAll(s, `"`, `\"`) + `"`
}

// --- ACLs ----------------------------------------------------------------------

const (
	seFileObject              = 1
	daclSecurityInformation   = 0x00000004
	protectedDaclSecurityInfo = 0x80000000
)

// applySDDL replaces path's DACL with the given SDDL (protected: no
// inheritance from parents). Used for directories/files setup owns.
func applySDDL(path, sddl string) error {
	var sd uintptr
	r, _, _ := procConvertStringToSDW.Call(uintptr(unsafe.Pointer(wstr(sddl))),
		1, uintptr(unsafe.Pointer(&sd)), 0)
	if r == 0 || sd == 0 {
		return fmt.Errorf("ConvertStringSecurityDescriptor(%s) failed", sddl)
	}
	defer procLocalFree.Call(sd)
	var present, defaulted int32
	var dacl uintptr
	r, _, _ = procGetSecurityDescDacl.Call(sd, uintptr(unsafe.Pointer(&present)),
		uintptr(unsafe.Pointer(&dacl)), uintptr(unsafe.Pointer(&defaulted)))
	if r == 0 || present == 0 {
		return fmt.Errorf("GetSecurityDescriptorDacl failed for %s", path)
	}
	r, _, callErr := procSetNamedSecurityW.Call(uintptr(unsafe.Pointer(wstr(path))),
		seFileObject, daclSecurityInformation|protectedDaclSecurityInfo,
		0, 0, dacl, 0)
	if r != 0 {
		return fmt.Errorf("SetNamedSecurityInfo(%s) failed: %v (code %d)", path, callErr, r)
	}
	return nil
}

// icaclsGrant merges a grant into an existing DACL (workspace and its
// parents, where replacing the DACL would strip the user's own ACEs).
// SID syntax (*S-1-5-...) is localization-proof. rights e.g. "(OI)(CI)M"
// or "(X)" for traverse-only on a parent folder.
func icaclsGrant(path, sid, rights string) error {
	out, err := runHidden("icacls.exe", path, "/grant", "*"+sid+":"+rights)
	if err != nil {
		return fmt.Errorf("icacls grant %s %s on %s: %v (%s)", sid, rights, path, err, out)
	}
	return nil
}

func icaclsRemove(path, sid string) {
	_, _ = runHidden("icacls.exe", path, "/remove:g", "*"+sid)
}

// --- local user management (NetUserAdd et al.) ---------------------------------

const (
	ufScript             = 0x0001
	ufAccountDisable     = 0x0002
	ufPasswdCantChange   = 0x0040
	ufNormalAccount      = 0x0200
	ufDontExpirePassword = 0x10000
	userPrivUser         = 1
	nerrUserExists       = 2224
	nerrUserNotFound     = 2221
	nerrGroupNotFound    = 2220
	errorMemberInGroup   = 1378
	errorMemberNotInGrp  = 1377
)

type userInfo1 struct {
	name        *uint16
	password    *uint16
	passwordAge uint32
	priv        uint32
	homeDir     *uint16
	comment     *uint16
	flags       uint32
	scriptPath  *uint16
}

// ensureAgentUser creates the museme account if absent, otherwise
// repairs it (fresh random password, password-never-expires, enabled,
// cannot change password). The password exists only in memory and in
// the scheduled-task registration; it is never logged or shown.
// Returns the account SID.
func ensureAgentUser(password string) (string, bool, error) {
	flags := uint32(ufScript | ufNormalAccount | ufDontExpirePassword | ufPasswdCantChange)
	info := userInfo1{
		name:     wstr(AgentUserName),
		password: wstr(password),
		priv:     userPrivUser,
		comment:  wstr("MuseME agent service account (non-admin)"),
		flags:    flags,
	}
	var paramErr uint32
	r, _, _ := procNetUserAdd.Call(0, 1, uintptr(unsafe.Pointer(&info)),
		uintptr(unsafe.Pointer(&paramErr)))
	created := true
	if r == nerrUserExists {
		created = false
		// Reset password (level 1003) and flags (level 1008).
		pwInfo := struct{ password *uint16 }{wstr(password)}
		r, _, _ = procNetUserSetInfo.Call(0, uintptr(unsafe.Pointer(wstr(AgentUserName))),
			1003, uintptr(unsafe.Pointer(&pwInfo)), uintptr(unsafe.Pointer(&paramErr)))
		if r != 0 {
			return "", false, fmt.Errorf("NetUserSetInfo(password) failed: code %d", r)
		}
		flagInfo := struct{ flags uint32 }{flags}
		r, _, _ = procNetUserSetInfo.Call(0, uintptr(unsafe.Pointer(wstr(AgentUserName))),
			1008, uintptr(unsafe.Pointer(&flagInfo)), uintptr(unsafe.Pointer(&paramErr)))
		if r != 0 {
			return "", false, fmt.Errorf("NetUserSetInfo(flags) failed: code %d", r)
		}
	} else if r != 0 {
		return "", false, fmt.Errorf("NetUserAdd(%s) failed: code %d (param %d)", AgentUserName, r, paramErr)
	}
	sid, err := lookupSID(AgentUserName)
	if err != nil {
		return "", created, err
	}
	// Ensure membership in BUILTIN\Users and NON-membership in
	// BUILTIN\Administrators, resolved by SID (never by name).
	if err := setGroupMembership(SIDUsers, sid, true); err != nil {
		return sid, created, err
	}
	if err := setGroupMembership(SIDAdmins, sid, false); err != nil {
		return sid, created, err
	}
	return sid, created, nil
}

// setGroupMembership adds/removes the account (by SID) to/from a local
// group identified by SID. The group name is resolved from the SID at
// runtime, so localized Windows works.
func setGroupMembership(groupSID, userSID string, add bool) error {
	groupFull, err := lookupNameBySID(groupSID)
	if err != nil {
		return err
	}
	groupName := groupFull
	if i := strings.LastIndex(groupFull, `\`); i >= 0 {
		groupName = groupFull[i+1:]
	}
	// LOCALGROUP_MEMBERS_INFO_0 { PSID }
	procConvertStringSid := advapi32.NewProc("ConvertStringSidToSidW")
	var sidPtr uintptr
	r, _, _ := procConvertStringSid.Call(uintptr(unsafe.Pointer(wstr(userSID))),
		uintptr(unsafe.Pointer(&sidPtr)))
	if r == 0 || sidPtr == 0 {
		return fmt.Errorf("ConvertStringSidToSid(%s) failed", userSID)
	}
	defer procLocalFree.Call(sidPtr)
	member := struct{ sid uintptr }{sidPtr}
	var code uintptr
	if add {
		code, _, _ = procNetLocalGroupAddMember.Call(0,
			uintptr(unsafe.Pointer(wstr(groupName))), 0,
			uintptr(unsafe.Pointer(&member)), 1)
		if code == errorMemberInGroup {
			return nil
		}
	} else {
		code, _, _ = procNetLocalGroupDelMember.Call(0,
			uintptr(unsafe.Pointer(wstr(groupName))), 0,
			uintptr(unsafe.Pointer(&member)), 1)
		if code == errorMemberNotInGrp {
			return nil
		}
	}
	if code != 0 {
		return fmt.Errorf("local group %s membership change failed: code %d", groupSID, code)
	}
	return nil
}

func deleteAgentUser() error {
	r, _, _ := procNetUserDel.Call(0, uintptr(unsafe.Pointer(wstr(AgentUserName))))
	if r == nerrUserNotFound {
		return nil
	}
	if r != 0 {
		return fmt.Errorf("NetUserDel(%s) failed: code %d", AgentUserName, r)
	}
	return nil
}

func agentUserExists() bool {
	var buf uintptr
	r, _, _ := procNetUserGetInfo.Call(0, uintptr(unsafe.Pointer(wstr(AgentUserName))),
		0, uintptr(unsafe.Pointer(&buf)))
	if buf != 0 {
		procNetApiBufferFree.Call(buf)
	}
	return r == 0
}

// --- processes -----------------------------------------------------------------

// killProcessesByPath terminates processes whose image path matches one
// of the given full paths (agent/tray during install/uninstall).
func killProcessesByPath(paths ...string) int {
	want := map[string]bool{}
	for _, p := range paths {
		want[strings.ToLower(filepath.Clean(p))] = true
	}
	const th32csSnapProcess = 0x00000002
	snap, _, _ := procCreateToolhelp.Call(th32csSnapProcess, 0)
	if snap == 0 || snap == ^uintptr(0) {
		return 0
	}
	defer procCloseHandle.Call(snap)
	type processEntry struct {
		size          uint32
		usage         uint32
		pid           uint32
		defaultHeapID uintptr
		moduleID      uint32
		threads       uint32
		parentPid     uint32
		priClassBase  int32
		flags         uint32
		exeFile       [260]uint16
	}
	var e processEntry
	e.size = uint32(unsafe.Sizeof(e))
	killed := 0
	r, _, _ := procProcess32FirstW.Call(snap, uintptr(unsafe.Pointer(&e)))
	for r != 0 {
		if img := processImagePath(e.pid); img != "" && want[strings.ToLower(filepath.Clean(img))] {
			if terminatePID(e.pid) {
				killed++
			}
		}
		r, _, _ = procProcess32NextW.Call(snap, uintptr(unsafe.Pointer(&e)))
	}
	return killed
}

func processImagePath(pid uint32) string {
	const processQueryLimited = 0x1000
	h, _, _ := procOpenProcess.Call(processQueryLimited, 0, uintptr(pid))
	if h == 0 {
		return ""
	}
	defer procCloseHandle.Call(h)
	buf := make([]uint16, 1024)
	size := uint32(len(buf))
	r, _, _ := procQueryFullImageNameW.Call(h, 0,
		uintptr(unsafe.Pointer(&buf[0])), uintptr(unsafe.Pointer(&size)))
	if r == 0 {
		return ""
	}
	return syscall.UTF16ToString(buf[:size])
}

func terminatePID(pid uint32) bool {
	const processTerminate = 0x0001
	h, _, _ := procOpenProcess.Call(processTerminate, 0, uintptr(pid))
	if h == 0 {
		return false
	}
	defer procCloseHandle.Call(h)
	r, _, _ := procTerminateProcess.Call(h, 1)
	return r != 0
}

// scheduleDeleteOnReboot marks a locked file (e.g. the running setup
// copy inside the tray dir during uninstall) for deletion at reboot.
func scheduleDeleteOnReboot(path string) {
	const moveFileDelayUntilReboot = 0x4
	procMoveFileExW.Call(uintptr(unsafe.Pointer(wstr(path))), 0, moveFileDelayUntilReboot)
}

// --- COM IDispatch (Schedule.Service) ------------------------------------------
//
// Minimal late-bound COM: enough to register tasks and read/write the
// task security descriptor without the service password ever touching
// disk or a command line. Schedule.Service is the same automation
// interface the v0.5.2 install script used from PowerShell for the
// GRGX grant; here it is driven directly.

type guid struct {
	data1 uint32
	data2 uint16
	data3 uint16
	data4 [8]byte
}

var (
	iidIDispatch = guid{0x00020400, 0x0000, 0x0000, [8]byte{0xC0, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x46}}
	iidNull      = guid{} // GetIDsOfNames/Invoke require IID_NULL
	clsidTaskSvc = guid{0x0F87369F, 0xA4E5, 0x4CFC, [8]byte{0xBD, 0x3E, 0x73, 0xE6, 0x15, 0x45, 0x72, 0xDD}}
)

const (
	vtEmpty    = 0
	vtI4       = 3
	vtBSTR     = 8
	vtDispatch = 9
	vtBool     = 11

	dispatchMethod      = 1
	dispatchPropertyGet = 2
	dispatchPropertyPut = 4
	dispidPropertyPut   = -3
	coinitApartment     = 0x2
	clsctxInprocServer  = 0x1
	localeUserDefault   = 0x0400
	// TASK_SECURITY_INFORMATION flags for Get/SetSecurityDescriptor.
	// Proven route (personal v0.5.2 installer, live on French Win11):
	// GetSecurityDescriptor(0xF) returns the FULL descriptor
	// (owner|group|DACL|SACL) and SetSecurityDescriptor(full, 0)
	// writes it back. The rc2 code used Get(4)/Set(daclOnly, 4)
	// (DACL_SECURITY_INFORMATION only); a clean Win11 VM rejected
	// that with ArgumentException "Value does not fall within the
	// expected range" — the scheduler wants the complete descriptor.
	allSecurityInfoFlag = 0xF // OWNER|GROUP|DACL|SACL
	setSecurityInfoFlag = 0   // write the full SDDL as given
)

type variant struct {
	vt       uint16
	reserved [3]uint16
	data     uintptr
	_        uintptr // pad to 24 bytes on amd64 (VARIANT is 24 bytes)
}

func varEmpty() variant { return variant{vt: vtEmpty} }
func varI4(n int32) variant {
	return variant{vt: vtI4, data: uintptr(uint32(n))}
}
func varBool(b bool) variant {
	v := variant{vt: vtBool}
	if b {
		v.data = uintptr(0xFFFF) // VARIANT_TRUE in low 16 bits
	}
	return v
}
func varBSTR(s string) variant {
	bstr, _, _ := procSysAllocString.Call(uintptr(unsafe.Pointer(wstr(s))))
	return variant{vt: vtBSTR, data: bstr}
}
func varDispatch(d *dispatch) variant {
	if d == nil {
		return varEmpty()
	}
	return variant{vt: vtDispatch, data: uintptr(d.ptr)}
}

func (v *variant) clear() {
	procVariantClear.Call(uintptr(unsafe.Pointer(v)))
}

func (v variant) asString() string {
	if v.vt != vtBSTR || v.data == 0 {
		return ""
	}
	n, _, _ := procSysStringLen.Call(v.data)
	buf := make([]uint16, n)
	if n > 0 {
		rtlMoveMemory := kernel32.NewProc("RtlMoveMemory")
		rtlMoveMemory.Call(uintptr(unsafe.Pointer(&buf[0])), v.data, n*2)
	}
	return syscall.UTF16ToString(buf)
}

type dispatch struct{ ptr unsafe.Pointer }

// ptrFromUintptr reinterprets a COM interface pointer returned as
// uintptr by a syscall as unsafe.Pointer (bit copy, vet-clean).
func ptrFromUintptr(u uintptr) unsafe.Pointer {
	return *(*unsafe.Pointer)(unsafe.Pointer(&u))
}

func (d *dispatch) vtable() *[7]uintptr {
	return (*[7]uintptr)(*(*unsafe.Pointer)(d.ptr))
}

func (d *dispatch) release() {
	if d != nil && d.ptr != nil {
		syscall.SyscallN(d.vtable()[2], uintptr(d.ptr)) // IUnknown::Release
		d.ptr = nil
	}
}

func (d *dispatch) dispID(name string) (int32, error) {
	names := []*uint16{wstr(name)}
	var id int32
	hr, _, _ := syscall.SyscallN(d.vtable()[5], uintptr(d.ptr), // GetIDsOfNames
		uintptr(unsafe.Pointer(&iidNull)),
		uintptr(unsafe.Pointer(&names[0])), 1, localeUserDefault,
		uintptr(unsafe.Pointer(&id)))
	if hr != 0 {
		return 0, fmt.Errorf("COM: no member %q (hr=0x%08x)", name, uint32(hr))
	}
	return id, nil
}

type dispParams struct {
	args       *variant
	namedIDs   *int32
	argCount   uint32
	namedCount uint32
}

func (d *dispatch) invoke(name string, flags uint16, args []variant) (variant, error) {
	id, err := d.dispID(name)
	if err != nil {
		return varEmpty(), err
	}
	// COM argument order is reversed in DISPPARAMS.
	rev := make([]variant, len(args))
	for i, a := range args {
		rev[len(args)-1-i] = a
	}
	params := dispParams{argCount: uint32(len(rev))}
	if len(rev) > 0 {
		params.args = &rev[0]
	}
	if flags == dispatchPropertyPut {
		named := int32(dispidPropertyPut)
		params.namedIDs = &named
		params.namedCount = 1
	}
	var result variant
	var excep [64]byte
	var argErr uint32
	hr, _, _ := syscall.SyscallN(d.vtable()[6], uintptr(d.ptr), // Invoke
		uintptr(uint32(id)),
		uintptr(unsafe.Pointer(&iidNull)),
		localeUserDefault, uintptr(flags),
		uintptr(unsafe.Pointer(&params)),
		uintptr(unsafe.Pointer(&result)),
		uintptr(unsafe.Pointer(&excep[0])),
		uintptr(unsafe.Pointer(&argErr)))
	// Caller-owned BSTR/dispatch args are freed by us after the call;
	// dispatch args keep their own reference (callee AddRefs).
	for i := range args {
		if args[i].vt == vtBSTR {
			procSysFreeString.Call(args[i].data)
		}
	}
	if hr != 0 {
		result.clear()
		return varEmpty(), fmt.Errorf("COM: %s failed (hr=0x%08x)", name, uint32(hr))
	}
	return result, nil
}

func (d *dispatch) call(name string, args ...variant) (variant, error) {
	return d.invoke(name, dispatchMethod, args)
}

func (d *dispatch) get(name string) (variant, error) {
	return d.invoke(name, dispatchPropertyGet, nil)
}

func (d *dispatch) getDispatch(name string) (*dispatch, error) {
	v, err := d.get(name)
	if err != nil {
		return nil, err
	}
	if v.vt != vtDispatch || v.data == 0 {
		v.clear()
		return nil, fmt.Errorf("COM: property %s is not an object", name)
	}
	return &dispatch{ptr: ptrFromUintptr(v.data)}, nil
}

func (d *dispatch) put(name string, value variant) error {
	v, err := d.invoke(name, dispatchPropertyPut, []variant{value})
	if err != nil {
		return err
	}
	v.clear()
	return nil
}

// comInit initializes COM (apartment) on this goroutine's thread.
// Callers must runtime.LockOSThread around COM use.
func comInit() error {
	hr, _, _ := procCoInitializeEx.Call(0, coinitApartment)
	// S_OK (0) or S_FALSE (1, already initialized) are both fine.
	if hr != 0 && hr != 1 {
		return fmt.Errorf("CoInitializeEx failed (hr=0x%08x)", uint32(hr))
	}
	return nil
}

func comUninit() { procCoUninitialize.Call() }

func createTaskService() (*dispatch, error) {
	var ptr uintptr
	hr, _, _ := procCoCreateInstance.Call(
		uintptr(unsafe.Pointer(&clsidTaskSvc)), 0, clsctxInprocServer,
		uintptr(unsafe.Pointer(&iidIDispatch)), uintptr(unsafe.Pointer(&ptr)))
	if hr != 0 || ptr == 0 {
		return nil, fmt.Errorf("CoCreateInstance(Schedule.Service) failed (hr=0x%08x)", uint32(hr))
	}
	return &dispatch{ptr: ptrFromUintptr(ptr)}, nil
}
