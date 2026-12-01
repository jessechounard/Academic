/*
 * Academic Setup: installs or removes the Academic libcurl.dll in the game folder.
 *
 * The game folder is found the way Steam records it: the Steam install path from the registry,
 * every library listed in steamapps/libraryfolders.vdf, and the app manifest's installdir. Install
 * backs up the game's own libcurl.dll as libcurl.original.dll and writes the DLL embedded in this
 * exe; Uninstall puts the backup back. academic.ini, if the player made one, is left alone.
 *
 * Build (after libcurl.dll, which setup.rc embeds):
 *     zig cc -target x86-windows-gnu -O2 -s -municode -Wl,--subsystem,windows -o AcademicSetup.exe \
 *         setup.c setup.rc -lshell32 -lole32
 */

#define WIN32_LEAN_AND_MEAN
#define _CRT_SECURE_NO_WARNINGS
#ifndef UNICODE
#define UNICODE
#define _UNICODE
#endif
#include <windows.h>
#include <shlobj.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <wchar.h>
#include "setup.h"

#ifndef VERSION
#define VERSION "dev"
#endif

#define APP_ID "209270"
#define GAME_EXE L"HeroAcademy.exe"
#define MARKER "Academic client loaded" /* a string only our DLL contains */
#define PATH_CAP 1024

static const BYTE *dll;
static DWORD dll_size;
static HWND dlg;

enum state { NO_GAME, NOT_INSTALLED, INSTALLED, OLDER_INSTALLED };

/* ------------------------------------------------------------------ files */

static int exists(const wchar_t *path) { return GetFileAttributesW(path) != INVALID_FILE_ATTRIBUTES; }

static void join(wchar_t *out, const wchar_t *dir, const wchar_t *name) {
    size_t n = wcslen(dir);
    _snwprintf(out, PATH_CAP, n && (dir[n - 1] == L'\\' || dir[n - 1] == L'/') ? L"%s%s" : L"%s\\%s", dir, name);
    out[PATH_CAP - 1] = 0;
}

/* Reads a whole file, NUL-terminated so text can be searched. Caller frees. */
static char *read_file(const wchar_t *path, DWORD *size) {
    HANDLE h = CreateFileW(path, GENERIC_READ, FILE_SHARE_READ | FILE_SHARE_WRITE, NULL, OPEN_EXISTING, 0, NULL);
    if (h == INVALID_HANDLE_VALUE)
        return NULL;
    LARGE_INTEGER len;
    char *buf = NULL;
    DWORD got = 0;
    if (GetFileSizeEx(h, &len) && len.QuadPart < 64 << 20 && (buf = malloc((size_t)len.QuadPart + 1))) {
        if (!ReadFile(h, buf, (DWORD)len.QuadPart, &got, NULL) || got != len.QuadPart) {
            free(buf);
            buf = NULL;
        } else {
            buf[got] = 0;
        }
    }
    CloseHandle(h);
    if (buf && size)
        *size = got;
    return buf;
}

static int contains(const char *buf, DWORD n, const char *needle) {
    size_t k = strlen(needle);
    for (DWORD i = 0; i + k <= n; i++)
        if (!memcmp(buf + i, needle, k))
            return 1;
    return 0;
}

/* ------------------------------------------------------------------ finding the game */

/* Finds the next "key" "value" pair in Steam's VDF text, starting at *p, and copies the value
 * (unescaped, converted from UTF-8) to out. Returns 0 when there are no more. */
static int vdf_next(const char **p, const char *key, wchar_t *out) {
    char quoted[64];
    snprintf(quoted, sizeof quoted, "\"%s\"", key);
    const char *s;
    while ((s = strstr(*p, quoted))) {
        s += strlen(quoted);
        *p = s;
        while (*s == ' ' || *s == '\t')
            s++;
        if (*s != '"')
            continue;
        char val[PATH_CAP];
        size_t n = 0;
        for (s++; *s && *s != '"' && n < sizeof val - 1; s++) {
            if (*s == '\\' && s[1])
                s++;
            val[n++] = *s;
        }
        val[n] = 0;
        *p = s;
        MultiByteToWideChar(CP_UTF8, 0, val, -1, out, PATH_CAP);
        return 1;
    }
    return 0;
}

static int game_in_library(const wchar_t *lib, wchar_t *out) {
    wchar_t path[PATH_CAP], dir[PATH_CAP], exe[PATH_CAP], installdir[PATH_CAP] = L"Hero Academy";
    join(path, lib, L"steamapps\\appmanifest_" APP_ID L".acf");
    char *acf = read_file(path, NULL);
    if (acf) {
        const char *p = acf;
        vdf_next(&p, "installdir", installdir);
        free(acf);
    }
    join(path, lib, L"steamapps\\common");
    join(dir, path, installdir);
    join(exe, dir, GAME_EXE);
    if (!exists(exe))
        return 0;
    wcscpy(out, dir);
    return 1;
}

static int find_game(wchar_t *out) {
    wchar_t steam[PATH_CAP] = L"";
    DWORD cb = sizeof steam;
    if (RegGetValueW(HKEY_CURRENT_USER, L"Software\\Valve\\Steam", L"SteamPath", RRF_RT_REG_SZ, NULL, steam, &cb)) {
        cb = sizeof steam;
        if (RegGetValueW(HKEY_LOCAL_MACHINE, L"SOFTWARE\\WOW6432Node\\Valve\\Steam", L"InstallPath", RRF_RT_REG_SZ,
                         NULL, steam, &cb))
            return 0;
    }
    for (wchar_t *c = steam; *c; c++)
        if (*c == L'/')
            *c = L'\\';
    if (game_in_library(steam, out))
        return 1;

    wchar_t vdf[PATH_CAP], lib[PATH_CAP];
    join(vdf, steam, L"steamapps\\libraryfolders.vdf");
    char *text = read_file(vdf, NULL);
    int found = 0;
    if (text) {
        const char *p = text;
        while (!found && vdf_next(&p, "path", lib))
            found = game_in_library(lib, out);
        free(text);
    }
    return found;
}

/* ------------------------------------------------------------------ install state */

static void game_dir(wchar_t *out) {
    GetDlgItemTextW(dlg, IDC_PATH, out, PATH_CAP);
    size_t n = wcslen(out);
    while (n && (out[n - 1] == L'\\' || out[n - 1] == L'/' || out[n - 1] == L' '))
        out[--n] = 0;
}

static enum state current_state(const wchar_t *dir) {
    wchar_t path[PATH_CAP];
    join(path, dir, GAME_EXE);
    if (!*dir || !exists(path))
        return NO_GAME;
    join(path, dir, L"libcurl.dll");
    DWORD n = 0;
    char *cur = read_file(path, &n);
    enum state st = NOT_INSTALLED;
    if (cur && contains(cur, n, MARKER))
        st = n == dll_size && !memcmp(cur, dll, n) ? INSTALLED : OLDER_INSTALLED;
    free(cur);
    return st;
}

static void refresh(void) {
    wchar_t dir[PATH_CAP];
    game_dir(dir);
    enum state st = current_state(dir);
    static const wchar_t *text[] = {
        [NO_GAME] = L"This folder doesn't contain the game (" GAME_EXE L"). In Steam, right-click the game, "
                    L"then Manage > Browse local files to find it.",
        [NOT_INSTALLED] = L"Found the game. Academic is not installed.",
        [INSTALLED] = L"Academic is installed. Start the game from Steam as usual.",
        [OLDER_INSTALLED] = L"An older version of Academic is installed. Install updates it.",
    };
    SetDlgItemTextW(dlg, IDC_STATUS, text[st]);
    EnableWindow(GetDlgItem(dlg, IDC_INSTALL), st == NOT_INSTALLED || st == OLDER_INSTALLED);
    EnableWindow(GetDlgItem(dlg, IDC_UNINSTALL), st == INSTALLED || st == OLDER_INSTALLED);
}

/* ------------------------------------------------------------------ actions */

/* Reports a failed step; err is the GetLastError() value from that step. */
static void fail(const wchar_t *what, DWORD err) {
    wchar_t msg[600];
    if (err == ERROR_SHARING_VIOLATION || err == ERROR_ACCESS_DENIED || err == ERROR_LOCK_VIOLATION)
        _snwprintf(msg, 600, L"%s\n\nIf the game is running, close it and try again. Otherwise, try running "
                             L"Academic Setup as administrator.", what);
    else
        _snwprintf(msg, 600, L"%s (error %lu).", what, err);
    msg[599] = 0;
    MessageBoxW(dlg, msg, L"Academic Setup", MB_ICONERROR);
}

static void install(void) {
    wchar_t dir[PATH_CAP], cur[PATH_CAP], bak[PATH_CAP], tmp[PATH_CAP];
    game_dir(dir);
    join(cur, dir, L"libcurl.dll");
    join(bak, dir, L"libcurl.original.dll");
    join(tmp, dir, L"libcurl.dll.new");

    /* Back up the game's own DLL. If Steam restored it since an earlier install, this refreshes
     * the backup; an older Academic DLL is never backed up. */
    if (current_state(dir) == NOT_INSTALLED && exists(cur) && !CopyFileW(cur, bak, FALSE)) {
        fail(L"Couldn't back up the game's libcurl.dll", GetLastError());
        return;
    }
    HANDLE h = CreateFileW(tmp, GENERIC_WRITE, 0, NULL, CREATE_ALWAYS, 0, NULL);
    DWORD wrote = 0;
    BOOL ok = h != INVALID_HANDLE_VALUE && WriteFile(h, dll, dll_size, &wrote, NULL) && wrote == dll_size;
    if (h != INVALID_HANDLE_VALUE)
        CloseHandle(h);
    if (ok && !MoveFileExW(tmp, cur, MOVEFILE_REPLACE_EXISTING))
        ok = FALSE;
    if (!ok) {
        DWORD err = GetLastError();
        DeleteFileW(tmp);
        fail(L"Couldn't replace libcurl.dll", err);
        return;
    }
    refresh();
    MessageBoxW(dlg, L"Academic is installed. Start the game from Steam as usual.", L"Academic Setup",
                MB_ICONINFORMATION);
}

static void uninstall(void) {
    wchar_t dir[PATH_CAP], cur[PATH_CAP], bak[PATH_CAP];
    game_dir(dir);
    join(cur, dir, L"libcurl.dll");
    join(bak, dir, L"libcurl.original.dll");
    if (!exists(bak)) {
        MessageBoxW(dlg,
                    L"The backup of the game's original libcurl.dll is missing.\n\nTo restore it, right-click the "
                    L"game in Steam, then Properties > Installed Files > Verify integrity of game files.",
                    L"Academic Setup", MB_ICONWARNING);
        return;
    }
    if (!MoveFileExW(bak, cur, MOVEFILE_REPLACE_EXISTING)) {
        fail(L"Couldn't restore the original libcurl.dll", GetLastError());
        return;
    }
    refresh();
    MessageBoxW(dlg, L"Academic is uninstalled. The game's original libcurl.dll is back in place.",
                L"Academic Setup", MB_ICONINFORMATION);
}

static int CALLBACK browse_init(HWND w, UINT msg, LPARAM lp, LPARAM data) {
    if (msg == BFFM_INITIALIZED && *(wchar_t *)data)
        SendMessageW(w, BFFM_SETSELECTIONW, TRUE, data);
    return 0;
}

static void browse(void) {
    wchar_t dir[PATH_CAP];
    game_dir(dir);
    BROWSEINFOW bi = {
        .hwndOwner = dlg,
        .lpszTitle = L"Choose the game folder (the one with " GAME_EXE L" in it).",
        .ulFlags = BIF_RETURNONLYFSDIRS | BIF_NEWDIALOGSTYLE,
        .lpfn = browse_init,
        .lParam = (LPARAM)dir,
    };
    PIDLIST_ABSOLUTE pidl = SHBrowseForFolderW(&bi);
    if (pidl) {
        if (SHGetPathFromIDListW(pidl, dir))
            SetDlgItemTextW(dlg, IDC_PATH, dir);
        CoTaskMemFree((void *)pidl);
    }
}

/* ------------------------------------------------------------------ dialog */

static INT_PTR CALLBACK dialog_proc(HWND w, UINT msg, WPARAM wp, LPARAM lp) {
    switch (msg) {
    case WM_INITDIALOG: {
        dlg = w;
        SetWindowTextW(w, L"Academic Setup " VERSION);
        wchar_t dir[PATH_CAP] = L"";
        find_game(dir);
        SetDlgItemTextW(w, IDC_PATH, dir); /* triggers refresh via EN_CHANGE */
        refresh();
        return TRUE;
    }
    case WM_COMMAND:
        switch (LOWORD(wp)) {
        case IDC_PATH:
            if (HIWORD(wp) == EN_CHANGE)
                refresh();
            return TRUE;
        case IDC_BROWSE:
            browse();
            return TRUE;
        case IDC_INSTALL:
            install();
            return TRUE;
        case IDC_UNINSTALL:
            uninstall();
            return TRUE;
        case IDCANCEL:
            EndDialog(w, 0);
            return TRUE;
        }
        break;
    }
    return FALSE;
}

int WINAPI wWinMain(HINSTANCE inst, HINSTANCE prev, PWSTR cmd, int show) {
    HRSRC res = FindResourceW(inst, MAKEINTRESOURCEW(IDR_DLL), (LPCWSTR)RT_RCDATA);
    HGLOBAL data = res ? LoadResource(inst, res) : NULL;
    dll = data ? LockResource(data) : NULL;
    dll_size = res ? SizeofResource(inst, res) : 0;
    if (!dll || !dll_size) {
        MessageBoxW(NULL, L"This copy of Academic Setup is damaged. Please download it again.", L"Academic Setup",
                    MB_ICONERROR);
        return 1;
    }
    CoInitializeEx(NULL, COINIT_APARTMENTTHREADED);
    DialogBoxW(inst, MAKEINTRESOURCEW(IDD_MAIN), NULL, dialog_proc);
    CoUninitialize();
    return 0;
}
