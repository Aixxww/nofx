import { t, type Language } from '../../i18n/translations'
import { BrandLogo } from './BrandLogo'

export function SiteFooter({ language }: { language: Language }) {
  return (
    <footer className="nofx-site-footer">
      <div className="nofx-site-footer-inner">
        <BrandLogo />
        <div>
          <p>{t('footerTitle', language)}</p>
          <p>{t('footerWarning', language)}</p>
        </div>
      </div>
    </footer>
  )
}
