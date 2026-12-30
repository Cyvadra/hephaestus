import { useEffect, useLayoutEffect, useMemo, useState, useRef, type ClipboardEvent, type KeyboardEvent, type ReactNode } from 'react'
import { ArrowUp, Blocks, Check, ShieldCheck, Undo2, Wrench, X } from 'lucide-react'
import { useTranslation } from 'react-i18next'
import { filesFromClipboard, formatSize } from '../lib/attachments'
import { toggleAuthorizationMode, toggleReasoningEffort, type AuthorizationMode } from '../lib/composerOptions'
import { composerDrafts, type UnsentMessage } from '../lib/composerDraft'
import { parseAttachmentPrefix } from '../lib/attachments'
import type { GenerationOptions, ReasoningEffort, SteeringMode } from '../api/types'
import { useHoverMenu } from '../lib/useHoverMenu'

interface Props {
  focusKey?: string
  /** Names the stored draft that the input box shows. */
  draftKey: string
  /** Changes when that draft was replaced from outside the input box. */
  draftRevision: number
  unsentMessages: UnsentMessage[]
  onSend: (text: string, files: File[], attachmentPrefix: string) => void
  commandHelp: string | null
  commandHelpLoading: boolean
  commandHelpFailed: boolean
  onCommandHelpRequest: (retry?: boolean) => void
  onStop: () => void
  steeringMode: SteeringMode
  onSteeringModeChange: (mode: SteeringMode) => void
  pendingSteering: string | null
  onCancelSteering: () => void
  disabled: boolean
  /** Keeps typed text in the box while the run cannot take it; /stop still sends. */
  sendBlocked?: boolean
  files: File[]
  filesError: string | null
  onFilesChange: (files: File[]) => void
  generationOptions: GenerationOptions
  webSearchAvailable: boolean
  onReasoningEffortChange: (effort: ReasoningEffort) => void
  onWebSearchToggle: (enabled: boolean) => void
  toolGroups: string[]
  activeToolGroups: string[]
  onToolGroupToggle: (toolGroup: string, active: boolean) => void
  plugins: string[]
  pluginDescriptions: Record<string, string>
  activePlugins: string[]
  onPluginToggle: (plugin: string, active: boolean) => void
  authorizationMode: AuthorizationMode
  onAuthorizationModeChange: (mode: AuthorizationMode) => void
  /** Only steer or stop the live run: hides commands and generation settings. */
  steeringOnly?: boolean
}

const reasoningChoices: ReasoningEffort[] = [
  'max',
  'high',
  'low',
  'none',
]

const SEND_SHORTCUT_STORAGE_KEY = 'hephaestus.sendShortcut'
type SendShortcut = 'enter' | 'ctrlEnter'

const sendShortcutChoices: SendShortcut[] = ['enter', 'ctrlEnter']

function getStoredSendShortcut(): SendShortcut {
  const stored = localStorage.getItem(SEND_SHORTCUT_STORAGE_KEY)
  return sendShortcutChoices.includes(stored as SendShortcut) ? stored as SendShortcut : 'enter'
}

export default function Composer({ focusKey, draftKey, draftRevision, unsentMessages, onSend, commandHelp, commandHelpLoading, commandHelpFailed, onCommandHelpRequest, onStop, steeringMode, onSteeringModeChange, pendingSteering, onCancelSteering, disabled, files, filesError, onFilesChange, generationOptions, webSearchAvailable, onReasoningEffortChange, onWebSearchToggle, toolGroups, activeToolGroups, onToolGroupToggle, plugins = [], pluginDescriptions = {}, activePlugins = [], onPluginToggle, authorizationMode, onAuthorizationModeChange, steeringOnly = false, sendBlocked = false }: Props) {
  const { t } = useTranslation()
  const [text, setTextState] = useState(() => composerDrafts.get(draftKey).text)
  const [attachmentPrefix, setAttachmentPrefix] = useState(() => composerDrafts.get(draftKey).attachmentPrefix)
  const textareaRef = useRef<HTMLTextAreaElement>(null)
  const fileInputRef = useRef<HTMLInputElement>(null)
  const firstMatchedCommandRef = useRef<HTMLButtonElement>(null)
  const reasoningRef = useRef<HTMLDivElement>(null)
  const reasoningMenu = useHoverMenu(reasoningRef)
  const sendShortcutTimerRef = useRef<number | null>(null)
  const [sendShortcutMenuOpen, setSendShortcutMenuOpen] = useState(false)
  const [sendShortcut, setSendShortcut] = useState<SendShortcut>(getStoredSendShortcut)

  const isCommand = !steeringOnly && text.trimStart().startsWith('/')
  const controlsDisabled = disabled || isCommand
  const canSend = text.trim() !== '' && (!sendBlocked || text.trim() === '/stop')
  const reasoningLabel = reasoningChoices.includes(generationOptions.reasoningEffort)
    ? t(`chat.reasoning.${generationOptions.reasoningEffort}`)
    : t('chat.reasoning.unavailable')
  const commandQuery = text.trimStart().toLowerCase()
  const commandSuggestions = useMemo(() => commandHelp
    ?.split('\n')
    .filter(line => line.trimStart().startsWith('/'))
    .sort((left, right) => left.localeCompare(right, 'en', { sensitivity: 'base' })) ?? [], [commandHelp])
  const matchedCommands = commandQuery === '/'
    ? []
    : commandSuggestions.filter(command => command.toLowerCase().startsWith(commandQuery))

  useEffect(() => {
    firstMatchedCommandRef.current?.scrollIntoView({ block: 'nearest' })
  }, [commandQuery, commandHelp])

  useEffect(() => {
    if (focusKey?.startsWith('new:')) textareaRef.current?.focus()
  }, [focusKey])

  useLayoutEffect(() => {
    const draft = composerDrafts.get(draftKey)
    setTextState(draft.text)
    setAttachmentPrefix(draft.attachmentPrefix)
  }, [draftKey, draftRevision])

  const setText = (value: string) => {
    setTextState(value)
    composerDrafts.update(draftKey, { text: value })
  }

  useEffect(() => () => {
    if (sendShortcutTimerRef.current != null) window.clearTimeout(sendShortcutTimerRef.current)
  }, [])

  const handleTextChange = (value: string) => {
    setText(value)
    if (!steeringOnly && value.trimStart().startsWith('/')) onCommandHelpRequest()
  }

  const renderCommandSuggestions = () => {
    if (commandHelpLoading) return <span className="command-suggestions-status">{t('chat.command.loading')}</span>
    if (commandHelpFailed) {
      return (
        <button type="button" className="command-suggestions-status" onClick={() => onCommandHelpRequest(true)}>
          {t('chat.command.failed')}
        </button>
      )
    }
    if (commandSuggestions.length === 0) return <span className="command-suggestions-status">{t('chat.command.unavailable')}</span>
    return commandSuggestions.map(command => {
      const [name, ...description] = command.split(' - ')
      const isMatch = matchedCommands.includes(command)
      const isFirstMatch = command === matchedCommands[0]
      return (
        <button
          type="button"
          role="option"
          aria-selected={isMatch}
          className={isMatch ? 'matched' : undefined}
          ref={isFirstMatch ? firstMatchedCommandRef : undefined}
          key={command}
          onClick={() => {
            setText(name)
            textareaRef.current?.focus()
          }}
        >
          <code>{name}</code>
          {description.length > 0 && <span>{description.join(' - ')}</span>}
        </button>
      )
    })
  }

  const submit = () => {
    const t = text.trim()
    if (!canSend) return
    // Sending moves the draft out of the box; a rejected message comes back.
    onSend(t, files, attachmentPrefix)
    if (fileInputRef.current) fileInputRef.current.value = ''
  }

  const handleKey = (e: KeyboardEvent<HTMLTextAreaElement>) => {
    const isCommandSubmit = isCommand && !e.shiftKey && !e.altKey
    const isShortcutSubmit = sendShortcut === 'ctrlEnter'
      ? e.ctrlKey || e.metaKey
      : !e.shiftKey && !e.altKey
    if (e.key === 'Enter' && !e.nativeEvent.isComposing && (isShortcutSubmit || isCommandSubmit)) {
      e.preventDefault()
      submit()
    }
  }

  const handlePaste = (e: ClipboardEvent<HTMLTextAreaElement>) => {
    if (disabled || steeringOnly || isCommand) return
    // Spreadsheets and rich-text editors put a rendered image beside the
    // text; when there is text, let the browser paste it as usual.
    if (e.clipboardData.types.includes('text/plain')) return
    const pasted = filesFromClipboard(e.clipboardData.items)
    if (pasted.length === 0) return
    e.preventDefault()
    onFilesChange([...files, ...pasted])
  }

  const selectSendShortcut = (shortcut: SendShortcut) => {
    setSendShortcut(shortcut)
    localStorage.setItem(SEND_SHORTCUT_STORAGE_KEY, shortcut)
    setSendShortcutMenuOpen(false)
  }

  // A single click on the label flips thinking on (at the default 深度 level)
  // or off, mirroring the 联网 toggle; the hover menu keeps offering every
  // level, and the button's active state tracks "thinking is on".
  const toggleReasoning = () => {
    if (controlsDisabled) return
    onReasoningEffortChange(toggleReasoningEffort(generationOptions.reasoningEffort))
  }

  const cancelSendShortcutTimer = () => {
    if (sendShortcutTimerRef.current == null) return
    window.clearTimeout(sendShortcutTimerRef.current)
    sendShortcutTimerRef.current = null
  }

  const openSendShortcutMenu = () => {
    cancelSendShortcutTimer()
    if (disabled || sendShortcutMenuOpen) return
    sendShortcutTimerRef.current = window.setTimeout(() => {
      sendShortcutTimerRef.current = null
      setSendShortcutMenuOpen(true)
    }, 1500)
  }

  const closeSendShortcutMenu = () => {
    cancelSendShortcutTimer()
    sendShortcutTimerRef.current = window.setTimeout(() => {
      sendShortcutTimerRef.current = null
      setSendShortcutMenuOpen(false)
    }, 250)
  }

  return (
    <div className="composer-panel">
      <div className="composer-card">
        {isCommand && (
          <div className="composer-hint">{t('chat.command.hint')}</div>
        )}
        {unsentMessages.map(unsent => (
          <div className="composer-steering-pending" role="status" key={unsent.id}>
            <span className="composer-steering-pending-label">{t('chat.compose.unsent')}</span>
            <span className="composer-steering-pending-text" title={unsent.draft.text}>{unsent.draft.text}</span>
            <button type="button" onClick={() => composerDrafts.restore(unsent.id)} title={t('chat.compose.unsentRestore')} aria-label={t('chat.compose.unsentRestore')}>
              <Undo2 aria-hidden="true" size={14} />
            </button>
            <button type="button" onClick={() => composerDrafts.delivered(unsent.id)} title={t('chat.compose.unsentDiscard')} aria-label={t('chat.compose.unsentDiscard')}>
              <X aria-hidden="true" size={14} />
            </button>
          </div>
        ))}
        {attachmentPrefix !== '' && (
          <div className="composer-files">
            <div className="composer-file">
              <span>{parseAttachmentPrefix(attachmentPrefix)?.attachments.map(attachment => attachment.path).join(', ')}</span>
              <button type="button" onClick={() => { setAttachmentPrefix(''); composerDrafts.update(draftKey, { attachmentPrefix: '' }) }} title={t('chat.compose.attachmentsRemove')} aria-label={t('chat.compose.attachmentsRemove')}>
                <X aria-hidden="true" size={14} />
              </button>
            </div>
          </div>
        )}
        {filesError && <div className="composer-files-error" role="alert">{filesError}</div>}
        {files.length > 0 && (
          <div className="composer-files" aria-live="polite">
            {files.map((file, index) => (
              <div className="composer-file" key={`${file.name}-${file.lastModified}-${index}`}>
                <span>{file.name} ({formatSize(file.size)})</span>
                <button type="button" onClick={() => onFilesChange(files.filter((_, currentIndex) => currentIndex !== index))} title={t('chat.files.remove', { name: file.name })} aria-label={t('chat.files.remove', { name: file.name })}>
                  <X aria-hidden="true" size={14} />
                </button>
              </div>
            ))}
          </div>
        )}
        {disabled && pendingSteering && (
          <div className="composer-steering-pending" aria-live="polite">
            <span className="composer-steering-pending-label">{t('chat.compose.steeringPending')}</span>
            <span className="composer-steering-pending-text" title={pendingSteering}>{pendingSteering}</span>
            <button type="button" onClick={onCancelSteering} title={t('chat.compose.steeringCancel')} aria-label={t('chat.compose.steeringCancel')}>
              <X aria-hidden="true" size={14} />
            </button>
          </div>
        )}
        {isCommand && (
          <div className="command-suggestions" role="listbox" aria-label={t('chat.command.suggestions')}>
            {renderCommandSuggestions()}
          </div>
        )}
        <div className="composer-input-row">
          <textarea
            ref={textareaRef}
            autoFocus
            value={text}
            onChange={e => handleTextChange(e.target.value)}
            onKeyDown={handleKey}
            onPaste={handlePaste}
            placeholder={steeringOnly ? t('chat.compose.subagentSteerPlaceholder') : disabled ? t('chat.compose.generating') : t('chat.compose.placeholder')}
            rows={3}
            className="composer-textarea"
          />
          <div className="composer-action-row">
            {!steeringOnly && <div className="composer-generation-controls">
              <div
                className="composer-reasoning-control"
                ref={reasoningRef}
                onMouseEnter={() => { if (!controlsDisabled) reasoningMenu.openOnHover() }}
                onMouseLeave={reasoningMenu.scheduleClose}
              >
                <button
                  type="button"
                  className={'composer-option-btn' + (generationOptions.reasoningEffort !== 'none' ? ' active' : '')}
                  disabled={controlsDisabled}
                  aria-haspopup="menu"
                  aria-expanded={reasoningMenu.open}
                  aria-pressed={generationOptions.reasoningEffort !== 'none'}
                  onClick={toggleReasoning}
                  onFocus={event => {
                    // Keyboard focus only: a mouse click also focuses the button,
                    // and must toggle thinking without pinning the menu open.
                    if (!controlsDisabled && event.currentTarget.matches(':focus-visible')) reasoningMenu.pinOpen()
                  }}
                  title={t('chat.reasoning.toggle')}
                >
                  <ThinkingIcon />
                  <span>{reasoningLabel}</span>
                </button>
                {reasoningMenu.open && (
                  <div className="composer-options-menu" role="menu" aria-label={t('chat.reasoning.select')} onMouseEnter={reasoningMenu.cancelClose} onMouseLeave={reasoningMenu.scheduleClose}>
                    {reasoningChoices.map(choice => (
                      <button
                        type="button"
                        role="menuitemradio"
                        aria-checked={generationOptions.reasoningEffort === choice}
                        key={choice}
                        onClick={() => {
                          onReasoningEffortChange(choice)
                          reasoningMenu.close()
                        }}
                      >
                        <span>{t(`chat.reasoning.${choice}`)}</span>
                        {generationOptions.reasoningEffort === choice && <Check aria-hidden="true" size={14} />}
                      </button>
                    ))}
                  </div>
                )}
              </div>
              <button
                type="button"
                className={'composer-option-btn' + (generationOptions.webSearch ? ' active' : '')}
                disabled={controlsDisabled || !webSearchAvailable}
                aria-pressed={generationOptions.webSearch}
                onClick={() => onWebSearchToggle(!generationOptions.webSearch)}
                title={!webSearchAvailable ? t('chat.compose.webSearchUnavailable') : generationOptions.webSearch ? t('chat.compose.webSearchEnabled') : t('chat.compose.webSearchDisabled')}
              >
                <WebIcon />
                <span>{t('chat.compose.webSearch')}</span>
              </button>
              <AuthorizationModeControl
                mode={authorizationMode}
                // Authorization is a runtime policy the server applies to the
                // next request, so it stays usable before the session exists
                // and while a generation is streaming.
                disabled={isCommand}
                onChange={onAuthorizationModeChange}
              />
              {toolGroups.length > 0 && (
                <SelectableOptionsControl
                  label={t('chat.compose.tools')}
                  menuLabel={t('chat.compose.toolGroups')}
                  title={t('chat.compose.selectToolGroups')}
                  icon={<Wrench aria-hidden="true" size={14} />}
                  options={toolGroups}
                  activeOptions={activeToolGroups}
                  disabled={controlsDisabled}
                  onToggle={onToolGroupToggle}
                />
              )}
              {plugins.length > 0 && (
                <SelectableOptionsControl
                  label={t('chat.compose.plugins')}
                  menuLabel={t('chat.compose.plugins')}
                  title={t('chat.compose.selectPlugins')}
                  icon={<Blocks aria-hidden="true" size={14} />}
                  options={plugins}
                  activeOptions={activePlugins}
                  descriptions={pluginDescriptions}
                  disabled={controlsDisabled}
                  onToggle={onPluginToggle}
                />
              )}
            </div>}
            <div className="composer-submit-controls">
              {disabled ? (
                <>
                  {text.trim() && (
                  <div className="composer-steering-modes" role="group" aria-label={t('chat.compose.steeringMode')}>
                    <button type="button" className={steeringMode === 'normal' ? 'active' : ''} aria-pressed={steeringMode === 'normal'} onClick={() => onSteeringModeChange('normal')}>
                      {t('chat.compose.steeringNormal')}
                    </button>
                    <button type="button" className={steeringMode === 'aggressive' ? 'active' : ''} aria-pressed={steeringMode === 'aggressive'} onClick={() => onSteeringModeChange('aggressive')}>
                      {t('chat.compose.steeringAggressive')}
                    </button>
                  </div>
                  )}
                  <button type="button" onClick={submit} disabled={!canSend} className="composer-send-btn composer-send-icon-btn" aria-label={t('chat.compose.send')} title={t('chat.compose.send')}>
                    <ArrowUp aria-hidden="true" size={18} strokeWidth={2.5} />
                  </button>
                  <button type="button" onClick={onStop} className="composer-stop-btn">
                    {t('chat.compose.stop')}
                  </button>
                </>
              ) : (
                <>
                <input ref={fileInputRef} type="file" multiple hidden onChange={event => {
                  const selected = Array.from(event.target.files ?? [])
                  // Reset, so that choosing the same file again fires another change.
                  event.target.value = ''
                  onFilesChange([...files, ...selected])
                }} />
                <div className="composer-upload-tooltip">
                  <button type="button" onClick={() => fileInputRef.current?.click()} disabled={isCommand} className="composer-upload-btn" aria-label={t('chat.files.uploadLabel')} aria-describedby="upload-file-limits">
                    <svg aria-hidden="true" width="16" height="16" viewBox="0 0 16 16" fill="none" xmlns="http://www.w3.org/2000/svg">
                      <path d="M5.5498 9.75V5H6.9502V9.75C6.9502 10.3299 7.4201 10.7998 8 10.7998C8.5799 10.7998 9.0498 10.3299 9.0498 9.75V4.5C9.0498 2.9536 7.7964 1.7002 6.25 1.7002C4.7036 1.7002 3.4502 2.9536 3.4502 4.5V9.75C3.4502 12.2629 5.4871 14.2998 8 14.2998C10.5129 14.2998 12.5498 12.2629 12.5498 9.75V4H13.9502V9.75C13.9502 13.0361 11.2861 15.7002 8 15.7002C4.71391 15.7002 2.0498 13.0361 2.0498 9.75V4.5C2.04981 2.1804 3.9304 0.299806 6.25 0.299805C8.5696 0.299805 10.4502 2.1804 10.4502 4.5V9.75C10.4502 11.1031 9.3531 12.2002 8 12.2002C6.6469 12.2002 5.5498 11.1031 5.5498 9.75Z" fill="currentColor" />
                    </svg>
                  </button>
                  <span id="upload-file-limits" role="tooltip">{t('chat.files.uploadLimits')}</span>
                </div>
                <div className="composer-send-shortcut-control" onMouseEnter={openSendShortcutMenu} onMouseLeave={closeSendShortcutMenu}>
                  <button
                    type="button"
                    onClick={submit}
                    disabled={!canSend}
                    className="composer-send-btn composer-send-icon-btn"
                    aria-label={t('chat.compose.send')}
                    title={t('chat.compose.send')}
                  >
                    <ArrowUp aria-hidden="true" size={18} strokeWidth={2.5} />
                  </button>
                  {sendShortcutMenuOpen && (
                    <div className="composer-options-menu composer-send-shortcut-menu" role="menu" aria-label={t('chat.compose.sendShortcut.select')} onMouseEnter={cancelSendShortcutTimer} onMouseLeave={closeSendShortcutMenu}>
                      {sendShortcutChoices.map(shortcut => (
                        <button
                          type="button"
                          role="menuitemradio"
                          aria-checked={sendShortcut === shortcut}
                          key={shortcut}
                          onClick={() => selectSendShortcut(shortcut)}
                        >
                          <span>{t(`chat.compose.sendShortcut.${shortcut}`)}</span>
                          {sendShortcut === shortcut && <Check aria-hidden="true" size={14} />}
                        </button>
                      ))}
                    </div>
                  )}
                </div>
                </>
              )}
            </div>
          </div>
        </div>
      </div>
    </div>
  )
}

function AuthorizationModeControl({ mode, disabled, onChange }: { mode: AuthorizationMode; disabled: boolean; onChange: (mode: AuthorizationMode) => void }) {
  const { t } = useTranslation()
  const allowAll = mode === 'allowAll'

  // A single switch, like 联网: highlighted means every sensitive action is
  // allowed for this session, unhighlighted means each one is asked for.
  return (
    <button
      type="button"
      className={'composer-option-btn' + (allowAll ? ' active' : '')}
      disabled={disabled}
      aria-pressed={allowAll}
      onClick={() => onChange(toggleAuthorizationMode(mode))}
      title={t(allowAll ? 'chat.compose.authorization.allowAll' : 'chat.compose.authorization.askEachTime')}
    >
      <ShieldCheck aria-hidden="true" size={14} />
      <span>{t('chat.compose.authorization.label')}</span>
    </button>
  )
}

interface SelectableOptionsControlProps {
  label: string
  menuLabel: string
  title: string
  icon: ReactNode
  options: string[]
  activeOptions: string[]
  descriptions?: Record<string, string>
  disabled: boolean
  onToggle: (option: string, active: boolean) => void
}

function SelectableOptionsControl({ label, menuLabel, title, icon, options, activeOptions, descriptions = {}, disabled, onToggle }: SelectableOptionsControlProps) {
  const controlRef = useRef<HTMLDivElement>(null)
  const menu = useHoverMenu(controlRef)

  return (
    <div
      className="composer-reasoning-control"
      ref={controlRef}
      onMouseEnter={() => { if (!disabled) menu.openOnHover() }}
      onMouseLeave={menu.scheduleClose}
    >
      <button
        type="button"
        className={'composer-option-btn' + (menu.open ? ' active' : '')}
        disabled={disabled}
        aria-haspopup="menu"
        aria-expanded={menu.open}
        onClick={menu.pinOpen}
        onFocus={() => {
          if (!disabled) menu.pinOpen()
        }}
        title={title}
      >
        {icon}
        <span>{label}</span>
      </button>
      {menu.open && (
        <div className="composer-options-menu composer-selection-menu" role="menu" aria-label={menuLabel} onMouseEnter={menu.cancelClose} onMouseLeave={menu.scheduleClose}>
          {options.map(option => {
            const active = activeOptions.includes(option)
            return (
              <button
                type="button"
                role="menuitemcheckbox"
                aria-checked={active}
                key={option}
                title={descriptions[option]}
                onClick={() => onToggle(option, !active)}
              >
                <span>{option}</span>
                {active && <Check aria-hidden="true" size={14} />}
              </button>
            )
          })}
        </div>
      )}
    </div>
  )
}

// DeepSeek 官方思考图标（轨道圆环 + 中心点）
function ThinkingIcon() {
  return (
    <svg aria-hidden="true" width="14" height="14" viewBox="0 0 16 16" fill="none" xmlns="http://www.w3.org/2000/svg">
      <path d="M8 6.77C8.6788 6.77 9.23 7.3212 9.23 8C9.23 8.6788 8.6788 9.23 8 9.23C7.3212 9.23 6.77 8.6788 6.77 8C6.77 7.3212 7.3212 6.77 8 6.77Z" fill="currentColor" />
      <path d="M10.5066 10.5066C7.3016 13.7116 3.5821 15.1861 2.198 13.802C0.8139 12.4179 2.2894 8.6984 5.4944 5.4934C8.6994 2.2884 12.4179 0.8139 13.802 2.198C15.1861 3.5821 13.7116 7.3016 10.5066 10.5066Z" stroke="currentColor" strokeWidth="1.4" strokeLinecap="round" strokeLinejoin="round" />
      <path d="M10.731 5.269C13.936 8.474 15.31 12.294 13.802 13.802C12.294 15.31 8.475 13.936 5.27 10.731C2.065 7.526 0.69 3.706 2.198 2.198C3.706 0.69 7.526 2.064 10.731 5.269Z" stroke="currentColor" strokeWidth="1.4" strokeLinecap="round" strokeLinejoin="round" />
    </svg>
  )
}

// DeepSeek 官方联网图标（地球）
function WebIcon() {
  return (
    <svg aria-hidden="true" width="14" height="14" viewBox="0 0 16 16" fill="none" xmlns="http://www.w3.org/2000/svg">
      <path d="M8 14.8492C9.5983 14.8492 10.8941 11.7828 10.8941 8C10.8941 4.2172 9.5983 1.1509 8 1.1509" stroke="currentColor" strokeWidth="1.4" strokeLinecap="round" strokeLinejoin="round" />
      <path d="M8 14.8492C6.4009 14.8492 5.105 11.7828 5.105 8C5.105 4.2172 6.4009 1.1509 8 1.1509" stroke="currentColor" strokeWidth="1.4" strokeLinecap="round" strokeLinejoin="round" />
      <path d="M8 1.1509C11.7824 1.1509 14.8487 4.2172 14.8487 8C14.8487 11.7828 11.7824 14.8492 8 14.8492C4.2168 14.8492 1.1504 11.7828 1.1504 8C1.1504 4.2172 4.2168 1.1509 8 1.1509Z" stroke="currentColor" strokeWidth="1.4" strokeLinecap="round" strokeLinejoin="round" />
      <path d="M1.64 8C1.64 8 14.36 8 14.36 8" stroke="currentColor" strokeWidth="1.4" strokeLinecap="round" strokeLinejoin="round" />
    </svg>
  )
}
