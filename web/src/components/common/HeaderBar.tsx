import { useState, useEffect, useRef } from 'react'
import { useLocation, useNavigate } from 'react-router-dom'
import { Check, ChevronDown, Globe, Settings, LogOut, Menu, X } from 'lucide-react'
import { t, type Language } from '../../i18n/translations'
import { getCurrentPageForPath, ROUTES, type Page } from '../../router/paths'
import { HyperliquidWalletConnect } from './HyperliquidWalletConnect'
import { BrandLogo } from './BrandLogo'
import { ThemeToggle } from './ThemeToggle'

interface HeaderBarProps {
  onLoginClick?: () => void
  isLoggedIn?: boolean
  isHomePage?: boolean
  currentPage?: Page
  language?: Language
  onLanguageChange?: (lang: Language) => void
  user?: { email: string } | null
  onLogout?: () => void
  onPageChange?: (page: Page) => void
  onLoginRequired?: (featureName: string) => void
}

// P14 (user decision 2026-12-05): the UI ships English + 简体中文 only.
// The id locale data stays in translations.ts (key-symmetric) but is no
// longer offered in the switcher.
const LANGUAGE_OPTIONS: { code: Language; label: string; short: string }[] = [
  { code: 'en', label: 'English', short: 'EN' },
  { code: 'zh', label: '简体中文', short: '中文' },
]

export default function HeaderBar({
  onLoginClick,
  isLoggedIn = false,
  currentPage,
  language = 'en',
  onLanguageChange,
  user,
  onLogout,
  onPageChange,
  onLoginRequired,
}: HeaderBarProps) {
  const navigate = useNavigate()
  const location = useLocation()
  const [menuOpen, setMenuOpen] = useState(false)
  const [userOpen, setUserOpen] = useState(false)
  const [langOpen, setLangOpen] = useState(false)
  const userRef = useRef<HTMLDivElement>(null)
  const langRef = useRef<HTMLDivElement>(null)
  const resolvedPage = currentPage ?? getCurrentPageForPath(location.pathname)
  useEffect(() => {
    const close = (event: MouseEvent) => {
      if (userRef.current && !userRef.current.contains(event.target as Node))
        setUserOpen(false)
      if (langRef.current && !langRef.current.contains(event.target as Node))
        setLangOpen(false)
    }
    const escape = (event: KeyboardEvent) => {
      if (event.key === 'Escape') {
        setUserOpen(false)
        setLangOpen(false)
        setMenuOpen(false)
      }
    }
    document.addEventListener('mousedown', close)
    document.addEventListener('keydown', escape)
    return () => {
      document.removeEventListener('mousedown', close)
      document.removeEventListener('keydown', escape)
    }
  }, [])
  useEffect(() => {
    setMenuOpen(false)
    setUserOpen(false)
    setLangOpen(false)
  }, [location.pathname])
  const tabs: { page: Page; path: string; label: string; auth: boolean }[] = [
    {
      page: 'traders',
      path: ROUTES.traders,
      label: t('configNav', language),
      auth: true,
    },
    { page: 'planning', path: ROUTES.planning, label: 'Frontier', auth: true },
    {
      page: 'trader',
      path: ROUTES.dashboard,
      label: t('dashboardNav', language),
      auth: true,
    },
    {
      page: 'strategy',
      path: ROUTES.strategy,
      label: t('strategyNav', language),
      auth: true,
    },
    {
      page: 'market',
      path: ROUTES.strategyMarket,
      label: t('p24b.market.nav', language),
      auth: true,
    },
    {
      page: 'backtest',
      path: ROUTES.backtest,
      label: t('backtest', language),
      auth: true,
    },
    {
      page: 'competition',
      path: ROUTES.competition,
      label: t('realtimeNav', language),
      auth: true,
    },
    { page: 'faq', path: ROUTES.faq, label: t('p14.chrome.helpTab', language), auth: false },
  ]
  const open = (tab: (typeof tabs)[number]) => {
    if (tab.auth && !isLoggedIn) {
      onLoginRequired?.(tab.label)
      return
    }
    onPageChange?.(tab.page)
    navigate(tab.path)
  }
  return (
    <nav className="header-bar nofx-navigation" aria-label={t('p14.chrome.mainNav', language)}>
      <div className="nofx-navigation-inner">
        <button
          className="nofx-home"
          onClick={() => navigate(ROUTES.home)}
          aria-label={t('p14.chrome.homeAria', language)}
        >
          <BrandLogo compact />
        </button>
        <div className={`nofx-nav-links lg:flex ${menuOpen ? 'is-open' : ''}`}>
          {tabs.map((tab) => (
            <button
              key={tab.page}
              onClick={() => open(tab)}
              aria-current={resolvedPage === tab.page ? 'page' : undefined}
              className="nofx-nav-link whitespace-nowrap"
            >
              {tab.label}
            </button>
          ))}
        </div>
        <div id="dash-header-slot" />
        <div className="nofx-navigation-actions">
          <ThemeToggle />
          <div className="nofx-user" ref={langRef}>
            <button
              className="nofx-lang-button"
              aria-label={t('p14.chrome.languageAria', language)}
              aria-haspopup="menu"
              aria-expanded={langOpen}
              onClick={() => setLangOpen(!langOpen)}
            >
              <Globe size={16} />
              <span>
                {LANGUAGE_OPTIONS.find((o) => o.code === language)?.short ??
                  'EN'}
              </span>
              <ChevronDown size={14} />
            </button>
            {langOpen && (
              <div className="nofx-user-menu nofx-lang-menu" role="menu">
                {LANGUAGE_OPTIONS.map((option) => (
                  <button
                    key={option.code}
                    role="menuitemradio"
                    aria-checked={language === option.code}
                    onClick={() => {
                      onLanguageChange?.(option.code)
                      setLangOpen(false)
                    }}
                  >
                    {option.label}
                    {language === option.code && <Check size={14} />}
                  </button>
                ))}
              </div>
            )}
          </div>
          <div className="nofx-nav-wallet">
            <HyperliquidWalletConnect
              language={language}
              isLoggedIn={isLoggedIn}
            />
          </div>
          {isLoggedIn && user ? (
            <div className="nofx-user" ref={userRef}>
              <button
                className="nofx-user-button"
                aria-label={t('p14.chrome.accountMenuAria', language, { email: user.email })}
                aria-expanded={userOpen}
                aria-controls="nofx-user-menu"
                onClick={() => setUserOpen(!userOpen)}
              >
                <span className="nofx-user-avatar">
                  {user.email[0].toUpperCase()}
                </span>
                <ChevronDown size={14} />
              </button>
              {userOpen && (
                <div className="nofx-user-menu" id="nofx-user-menu">
                  <div className="nofx-user-identity">
                    <small>{t('p14.chrome.signedInAs', language)}</small>
                    <strong>{user.email}</strong>
                  </div>
                  <button
                    onClick={() => {
                      navigate(ROUTES.settings)
                      setUserOpen(false)
                    }}
                  >
                    <Settings size={16} /> {t('p14.chrome.accountSettings', language)}
                  </button>
                  {onLogout && (
                    <button
                      className="nofx-sign-out"
                      onClick={() => {
                        onLogout()
                        setUserOpen(false)
                      }}
                    >
                      <LogOut size={16} />
                      {t('exitLogin', language)}
                    </button>
                  )}
                </div>
              )}
            </div>
          ) : (
            resolvedPage !== 'login' &&
            resolvedPage !== 'register' && (
              <button
                className="nofx-sign-in"
                onClick={() =>
                  onLoginClick ? onLoginClick() : navigate(ROUTES.login)
                }
              >
                {t('signIn', language)}
              </button>
            )
          )}
          <button
            className="nofx-nav-toggle lg:hidden"
            aria-label={menuOpen ? t('p14.chrome.closeNav', language) : t('p14.chrome.openNav', language)}
            aria-expanded={menuOpen}
            onClick={() => setMenuOpen(!menuOpen)}
          >
            {menuOpen ? <X size={20} /> : <Menu size={20} />}
          </button>
        </div>
      </div>
    </nav>
  )
}
