// Answers /neoswitch:login, /neoswitch:status, /neoswitch:on and /neoswitch:off in Claude Code itself, without a model reply. As skills they end in a model turn that repeats the command's output: about 26 s on a session switched to Gemini, which /neoswitch:on spends on Gemini right after switching, a sign-in link a model may copy wrongly, notes a model may shorten, such as the one saying other windows still run an earlier NeoSwitch, and no answer at all while the switched session's model fails, when status matters most. Here the output shows at once, verbatim, and /neoswitch:login asks for the code in Claude Code's own dialog, which keeps it out of the conversation.
//
// The commands run with the same environment as the skills' commands: a spawned process gets Claude Code's own environment, which the project settings were applied to, under the variables of hookEnv.
//
// The skills stay: they register the commands, and they answer wherever this module does not, such as an older Claude Code, WSL or the desktop app over SSH. Before the command has run, any problem hands the command to the skill; after, it is answered here, because running the skill too would start a second sign-in and void the link the user may already have opened.
import type { EngineInterface, Register } from 'claude-code'

// The first Claude Code version whose command output can stay out of model requests (isTextDisplayOnly). cmd/neoswitch/claudeversion.go holds the same number for the hint the skill shows on older versions.
const MIN_VERSION = [2, 1, 326]

// The CLI ends its output in dialog mode with this line, naming the dialog to open (see dialogLine in cmd/neoswitch/signin.go).
const DIALOG_LINE = '@neoswitch-dialog '

// How the CLI reports the error it exits with; shown in the answer rather than as it comes, so it is not shown twice.
const ERROR_PREFIX = 'neoswitch: '

type Ran = { code: number | null; stdout: string; errors: string[] }

type Dialog = 'browser' | 'code' | 'again'

const CHOICES: Record<Dialog, { question: string; keep: string; cancel?: string }> = {
  browser: {
    question: 'Sign in in the browser that opened, or open the link above anywhere and paste the code the page shows under Type something.',
    keep: 'I signed in in the browser',
    cancel: 'Cancel this sign-in',
  },
  code: {
    question: 'Open the link above in any browser, sign in, and paste the code the page shows under Type something.',
    keep: 'Paste the code later',
    cancel: 'Cancel this sign-in',
  },
  again: {
    question: 'Open the link above, sign in with the other Google account, and paste the code the page shows under Type something.',
    keep: 'Paste the code later',
    cancel: 'Keep the current sign-in',
  },
}

// Claude Code's header keeps naming the Claude model a session asks for, so while this session's model requests go to Gemini a line under the prompt says which model answers. The daemon decides where a session's requests go and `neoswitch label` asks it, so the line is checked again after every NeoSwitch command and, while it shows or a sign-in may still finish in the browser, before each prompt: the session can also be switched from a terminal, the browser or another window's /neoswitch:on.
let labelled = false
let signingIn = false

export const register: Register = on => {
  on('prompt.submit', async ($, e, next) => {
    if (labelled || signingIn) void refreshLabel($)
    return next(e)
  })

  on('command.run', { command: 'neoswitch:login' }, async ($, e, next) => {
    if (!(await supported($))) return next(e)
    let started = false
    try {
      const env = await commandEnv($)
      const project = env.CLAUDE_PROJECT_DIR ?? ''
      const arg = e.args.trim()
      started = true
      if (arg !== '' && arg !== 'cancel') {
        // The code goes on stdin, not the command line, where other programs on the computer could read it.
        $.ui.log('Checking the code…')
        const checked = answer(await run($, env, ['antigravity', 'login', '--on', project, '-'], arg))
        void refreshLabel($)
        return checked
      }
      const ran = await run($, env, ['antigravity', 'login', '--on', project, ...(arg === '' ? [] : [arg])])
      const { text, dialog } = splitDialog(ran.stdout)
      if (dialog !== undefined) {
        // Asked after the answer, so the link above is shown before the dialog covers the prompt.
        signingIn = true
        void askForCode($, env, project, dialog, linkIn(text)).then(() => refreshLabel($))
      }
      void refreshLabel($)
      return answer({ ...ran, stdout: text })
    } catch (err) {
      if (!started) return next(e)
      return { text: `NeoSwitch: ${message(err)}. Run /neoswitch:login again.`, isTextDisplayOnly: true as const }
    }
  })

  for (const command of ['status', 'on', 'off'] as const) {
    on('command.run', { command: `neoswitch:${command}` }, async ($, e, next) => {
      if (!(await supported($))) return next(e)
      let started = false
      try {
        const env = await commandEnv($)
        started = true
        const cliArgs = command === 'status' && e.args.trim() === '-v'
          ? [command, '-v', env.CLAUDE_PROJECT_DIR ?? '']
          : [command, env.CLAUDE_PROJECT_DIR ?? '']
        const shown = answer(await run($, env, cliArgs), `/neoswitch:${command}`)
        void refreshLabel($)
        return shown
      } catch (err) {
        if (!started) return next(e)
        // After the command ran, the skill would run it a second time.
        const where = command === 'status' ? '' : ' Run /neoswitch:status to see where this session stands.'
        return { text: `NeoSwitch: ${message(err)}.${where}`, isTextDisplayOnly: true as const }
      }
    })
  }
}

// supported tells whether this Claude Code keeps the answer from the model; otherwise the skill answers. An engine too old to report its version throws here, which counts as too old.
async function supported($: EngineInterface): Promise<boolean> {
  try {
    const { version } = await $.session.version()
    const parts = /^(\d+)\.(\d+)\.(\d+)/.exec(version)
    if (parts === null) return false
    for (const [i, min] of MIN_VERSION.entries()) {
      const n = Number(parts[i + 1])
      if (n !== min) return n > min
    }
    return true
  } catch {
    return false
  }
}

// commandEnv is what the skill's command would run with: the session's variables, which tell the CLI which session to switch, and dialog mode.
async function commandEnv($: EngineInterface): Promise<Record<string, string>> {
  const env = await $.process.hookEnv()
  if (!env.CLAUDE_PLUGIN_ROOT || !env.CLAUDE_PROJECT_DIR) throw new Error('Claude Code did not name the plugin or project folder')
  return { ...env, NEOSWITCH_DIALOG: '1' }
}

// run runs the plugin's CLI and shows its progress and warnings once it is done. It is one $.process.run call, not a stream: a hook gets 10 s of its own time, and the time spent reading a spawned process's stream counts, while a $ call in flight does not, so the first run after an install or update, which builds or downloads NeoSwitch, or a first sign-in, which installs agy, was cut off. Those can take minutes; ready() says so before.
async function run($: EngineInterface, env: Record<string, string>, args: string[], input?: string): Promise<Ran> {
  if (!(await ready($, env, args[0]))) $.ui.log('NeoSwitch: getting ready after an install or update; this can take up to a minute.')
  const ran = await execScript($, env, args, { timeoutMs: 600_000, input })
  const errors: string[] = []
  for (const line of ran.stderr.split('\n')) {
    if (line.startsWith(ERROR_PREFIX)) errors.push(line.slice(ERROR_PREFIX.length))
    // The CLI repeats the heads-up ready() already gave.
    else if (line.trim() !== '' && !line.startsWith('NeoSwitch: getting ready')) $.ui.log(line)
  }
  return { code: ran.exitCode, stdout: ran.stdout, errors }
}

// execScript runs plugin/neoswitch.sh with args. On Windows that script needs Git for Windows' bash, and the vetted bash is run with Git's tools added to PATH. The error when Git Bash is missing names what to install and which variable points at an existing copy.
async function execScript($: EngineInterface, env: Record<string, string>, args: string[], options: { timeoutMs: number; input?: string }) {
  const script = `${env.CLAUDE_PLUGIN_ROOT}/plugin/neoswitch.sh`
  let argv = [script, ...args]
  let childEnv = env
  if (isWindows(env)) {
    const bash = await findGitBash($, env)
    if (!bash) throw gitBashMissing()
    argv = [bash, script, ...args]
    childEnv = withBashPath(env, bash)
  }
  return $.process.run(argv, {
    cwd: env.CLAUDE_PROJECT_DIR,
    env: childEnv,
    timeoutMs: options.timeoutMs,
    ...(options.input === undefined ? {} : { stdin: options.input }),
  })
}

// ready reports whether the CLI starts at once; any problem counts as ready, so it never adds a note of its own.
async function ready($: EngineInterface, env: Record<string, string>, subcommand?: string): Promise<boolean> {
  try {
    if (isWindows(env) && !(await findGitBash($, env))) return true
    const argv = subcommand ? ['--ready', subcommand] : ['--ready']
    return (await execScript($, env, argv, { timeoutMs: 10_000 })).exitCode === 0
  } catch {
    return true
  }
}

function isWindows(env: Record<string, string>): boolean {
  const os = (env.OS ?? '').toLowerCase()
  if (os !== '') return os === 'windows_nt'
  // Some Claude Code builds omit OS from hookEnv; a drive-letter plugin root still marks Windows.
  return /^[A-Za-z]:[\\/]/.test(env.CLAUDE_PLUGIN_ROOT ?? '')
}

let gitBash: string | undefined
let windowsPath = ''

// windowsLookup reads only the Windows variables and executable search paths needed to find Git Bash.
// hookEnv on Windows carries the variables Claude Code adds for hooks, not the process-wide PATH or ProgramFiles, so they are read from cmd.exe once. `set` prints a value as it is; echoing %PATH% would run whatever follows an & in it.
// It and the bash probes run in the plugin's folder: Windows and `where` look in the working directory before PATH, and a project must not get its own cmd.exe, git.exe or bash.exe run by being open.
async function windowsLookup($: EngineInterface, env: Record<string, string>): Promise<{ values: Record<string, string>; git: string[]; bash: string[] }> {
  const values: Record<string, string> = {}
  const git: string[] = []
  const bash: string[] = []
  const script = ['set PATH', 'set CLAUDE_CODE_GIT_BASH_PATH', 'set ProgramFiles', 'set ProgramW6432', 'set LOCALAPPDATA', 'echo __NEO_WHERE_GIT__', 'where git', 'echo __NEO_WHERE_BASH__', 'where bash'].join('& ')
  try {
    const ran = await $.process.run(['cmd.exe', '/d', '/s', '/c', script], { cwd: env.CLAUDE_PLUGIN_ROOT, env, timeoutMs: 5_000 })
    let section = 'vars'
    for (const rawLine of ran.stdout.replace(/\r/g, '').split('\n')) {
      const line = rawLine.trim()
      if (line === '__NEO_WHERE_GIT__') {
        section = 'git'
        continue
      }
      if (line === '__NEO_WHERE_BASH__') {
        section = 'bash'
        continue
      }
      if (section === 'vars') {
        // `set NAME` prints every variable whose name starts with NAME, in the case it was defined with.
        const at = line.indexOf('=')
        if (at > 0) values[line.slice(0, at).toUpperCase()] = line.slice(at + 1).trim()
      } else if (/^[A-Za-z]:[\\/].+\.exe$/i.test(line)) {
        if (section === 'git') git.push(line)
        else bash.push(line)
      }
    }
  } catch {
    // Leave the lookup empty; an explicit CLAUDE_CODE_GIT_BASH_PATH is still probed below.
  }
  return { values, git, bash }
}

// findGitBash locates Git for Windows' bash.exe in CLAUDE_CODE_GIT_BASH_PATH, the standard install folders, where git, then PATH entries that name Git. A System32 bash is the WSL launcher, whose paths the native Windows scripts cannot use, so it is skipped.
async function findGitBash($: EngineInterface, env: Record<string, string>): Promise<string | undefined> {
  if (gitBash !== undefined) return gitBash
  const looked = await windowsLookup($, env)
  const values = looked.values
  windowsPath = values.PATH ?? ''
  const candidates: string[] = []
  const explicit = ((env.CLAUDE_CODE_GIT_BASH_PATH ?? '').trim() || values.CLAUDE_CODE_GIT_BASH_PATH || '').trim().replace(/^"|"$/g, '')
  if (explicit !== '') candidates.push(explicit)
  const addInstall = (root: string | undefined) => {
    if (!root) return
    const base = root.replace(/[\\/]+$/, '')
    candidates.push(`${base}\\Git\\bin\\bash.exe`, `${base}\\Git\\usr\\bin\\bash.exe`)
  }
  addInstall(values.PROGRAMFILES)
  addInstall(values.PROGRAMW6432)
  addInstall(values['PROGRAMFILES(X86)'])
  const local = (values.LOCALAPPDATA ?? '').replace(/[\\/]+$/, '')
  if (local !== '') {
    candidates.push(`${local}\\Programs\\Git\\bin\\bash.exe`, `${local}\\Programs\\Git\\usr\\bin\\bash.exe`)
  }
  for (const executable of looked.git) {
    const dir = executable.replace(/[\\/][^\\/]*$/, '')
    const base = /[\\/](cmd|bin)$/i.test(dir) ? dir.replace(/[\\/](cmd|bin)$/i, '') : dir
    candidates.push(`${base}\\bin\\bash.exe`, `${base}\\usr\\bin\\bash.exe`)
  }
  for (const executable of looked.bash) {
    if (!/[\\/]windows[\\/](system32|syswow64)[\\/]/i.test(executable)) candidates.push(executable)
  }
  for (const raw of (values.PATH ?? '').split(';')) {
    const dir = raw.trim().replace(/^"|"$/g, '')
    if (dir === '' || !/git|bash/i.test(dir) || /[\\/]windows[\\/](system32|syswow64)[\\/]?$/i.test(dir)) continue
    candidates.push(`${dir}\\bash.exe`, `${dir}\\..\\bin\\bash.exe`, `${dir}\\..\\usr\\bin\\bash.exe`)
  }
  const seen = new Set<string>()
  for (const candidate of candidates) {
    const key = candidate.toLowerCase()
    if (seen.has(key)) continue
    seen.add(key)
    try {
      const probe = await $.process.run([candidate, '--version'], { cwd: env.CLAUDE_PLUGIN_ROOT, env, timeoutMs: 5_000 })
      if (probe.exitCode === 0 && /bash/i.test(probe.stdout)) {
        gitBash = candidate
        return candidate
      }
    } catch {
      // Not an executable on this machine; try the next place Git for Windows installs bash.
    }
  }
  return undefined
}

// withBashPath adds Git's usr/bin and ucrt64/bin (mingw64/bin before Git for Windows 2.56), where the scripts' POSIX tools live, ahead of the Windows PATH Claude Code passes, where tools such as find.exe have different rules.
function withBashPath(env: Record<string, string>, bash: string): Record<string, string> {
  const dir = bash.replace(/[\\/][^\\/]*$/, '')
  const entries = [dir]
  if (/[\\/]usr[\\/]bin$/i.test(dir)) {
    const root = dir.replace(/[\\/]usr[\\/]bin$/i, '')
    entries.push(`${root}\\ucrt64\\bin`, `${root}\\mingw64\\bin`)
  } else if (/[\\/]bin$/i.test(dir)) {
    const root = dir.slice(0, -4)
    entries.push(`${root}\\usr\\bin`, `${root}\\ucrt64\\bin`, `${root}\\mingw64\\bin`)
  }
  const current = env.PATH || env.Path || windowsPath
  const clean = { ...env }
  delete clean.PATH
  delete clean.Path
  return { ...clean, PATH: [...entries, current].filter(part => part !== '').join(';') }
}

function gitBashMissing(): Error {
  return new Error("Git Bash was not found. NeoSwitch's Windows plugin needs Git for Windows (https://git-scm.com/download/win), or set CLAUDE_CODE_GIT_BASH_PATH to its bash.exe, then try again")
}

// answer shows what the CLI said; command is the one to run again when it stopped without saying why.
function answer(ran: Ran, command = '/neoswitch:login'): { text: string; isTextDisplayOnly: true } {
  const parts = [ran.stdout.trim(), ...ran.errors].filter(part => part !== '')
  if (parts.length === 0 && ran.code !== 0) parts.push(`NeoSwitch stopped without saying why. Run ${command} again.`)
  return { text: parts.join('\n'), isTextDisplayOnly: true }
}

function splitDialog(stdout: string): { text: string; dialog?: Dialog } {
  const lines = stdout.replace(/\n+$/, '').split('\n')
  const last = lines[lines.length - 1] ?? ''
  if (!last.startsWith(DIALOG_LINE)) return { text: stdout }
  const dialog = last.slice(DIALOG_LINE.length).trim()
  if (dialog !== 'browser' && dialog !== 'code' && dialog !== 'again') return { text: lines.slice(0, -1).join('\n') }
  return { text: lines.slice(0, -1).join('\n'), dialog }
}

function linkIn(text: string): string {
  return text.split('\n').find(line => line.startsWith('https://')) ?? ''
}

// askForCode finishes the sign-in from the dialog. Closing the dialog leaves the sign-in waiting: the browser can still finish it, and /neoswitch:login followed by the code still does.
async function askForCode($: EngineInterface, env: Record<string, string>, project: string, dialog: Dialog, link: string): Promise<void> {
  const choices = CHOICES[dialog]
  const later = () => $.ui.log('The link works for 10 minutes. To finish later, run /neoswitch:login followed by the code the page shows.')
  try {
    let picked: string
    try {
      picked = await $.ui.ask(choices.question, [choices.keep, ...(choices.cancel === undefined ? [] : [choices.cancel])])
    } catch {
      later()
      return
    }
    picked = picked.trim()
    if (picked === choices.cancel) {
      logAnswer($, await run($, env, ['antigravity', 'login', 'cancel']))
    } else if (picked === choices.keep && dialog === 'browser') {
      logAnswer($, await run($, env, ['status', project]))
    } else if (picked === choices.keep || picked === '') {
      later()
    } else {
      $.ui.log('Checking the code…')
      // The link shown lets the CLI refuse a code for a sign-in another /neoswitch:login replaced meanwhile, before agy spends it.
      logAnswer($, await run($, { ...env, NEOSWITCH_SIGN_IN_LINK: link }, ['antigravity', 'login', '--on', project, '-'], picked))
    }
  } catch (err) {
    $.ui.log(`NeoSwitch: ${message(err)}. Run /neoswitch:login again.`)
  }
}

function logAnswer($: EngineInterface, ran: Ran): void {
  for (const line of answer(ran).text.split('\n')) {
    if (line.trim() !== '') $.ui.log(line)
  }
}

function message(err: unknown): string {
  return (err instanceof Error ? err.message : String(err)).replace(/\.$/, '')
}

// refreshLabel pins the line `neoswitch label` prints, or removes it when it prints none. It runs the binary already built (--cached), so it never builds or downloads, and any problem leaves the line as it was.
async function refreshLabel($: EngineInterface): Promise<void> {
  try {
    const env = await commandEnv($)
    const ran = await execScript($, env, ['--cached', 'label'], { timeoutMs: 10_000 })
    const line = ran.stdout.trim()
    // A binary from before the command prints its usage and fails.
    if (ran.exitCode !== 0 || (line !== '' && (!line.endsWith(' answers this session') || line.includes('\n')))) return
    $.ui.status(line === '' ? undefined : line)
    labelled = line !== ''
  } catch {
    // The line stays as it was.
  }
}
