import { useMemo, useState } from 'react'
import { HelpCircle } from 'lucide-react'
import { DeepVoidBackground } from '../common/DeepVoidBackground'
import { FAQSearchBar } from './FAQSearchBar'
import { FAQSidebar } from './FAQSidebar'
import { FAQContent } from './FAQContent'
import { faqCategories, faqItemSearchText } from '../../data/faqData'
import type { FAQCategory } from '../../data/faqData'
import { useLanguage } from '../../contexts/LanguageContext'
import { t } from '../../i18n/translations'

export function FAQLayout() {
  const { language } = useLanguage()
  const tc = (key: string, params?: Record<string, string | number>) =>
    t('p14.chrome.' + key, language, params)
  const [searchTerm, setSearchTerm] = useState('')
  const [activeItemId, setActiveItemId] = useState<string | null>(null)

  const filteredCategories = useMemo(() => {
    if (!searchTerm.trim()) return faqCategories

    const term = searchTerm.toLowerCase()
    const filtered: FAQCategory[] = []
    faqCategories.forEach((category) => {
      const matchingItems = category.items.filter((item) =>
        faqItemSearchText(item).includes(term)
      )
      if (matchingItems.length > 0) {
        filtered.push({ ...category, items: matchingItems })
      }
    })
    return filtered
  }, [searchTerm])

  const totalItems = useMemo(
    () =>
      faqCategories.reduce((sum, category) => sum + category.items.length, 0),
    []
  )

  const handleItemClick = (_categoryId: string, itemId: string) => {
    const element = document.getElementById(itemId)
    if (!element) return
    const offset = 100
    const top =
      element.getBoundingClientRect().top + window.pageYOffset - offset
    window.scrollTo({ top, behavior: 'smooth' })
  }

  return (
    <DeepVoidBackground className="py-8 pt-24" disableAnimation>
      <div className="mx-auto w-full max-w-6xl px-4 md:px-8">
        {/* page header — shared workspace title and search */}
        <div className="mb-8 border-b border-nofx-gold/20 pb-6">
          <div className="flex flex-col gap-4 md:flex-row md:items-center md:justify-between">
            <div className="flex items-center gap-4">
              <div className="flex h-12 w-12 items-center justify-center rounded-xl border border-nofx-gold/30 bg-nofx-bg-lighter text-nofx-gold md:h-14 md:w-14">
                <HelpCircle className="h-6 w-6 md:h-7 md:w-7" />
              </div>
              <div>
                <h1 className="font-sans text-2xl font-bold tracking-tight text-nofx-text md:text-3xl">
                  {tc('faqTitle')}
                </h1>
                <p className="mt-1 font-sans text-xs tracking-normal text-nofx-text-muted">
                  {tc('faqSubtitle', { count: totalItems })}
                </p>
              </div>
            </div>
            <div className="w-full md:w-80">
              <FAQSearchBar
                searchTerm={searchTerm}
                onSearchChange={setSearchTerm}
              />
            </div>
          </div>
        </div>

        {/* content */}
        <div className="flex gap-8">
          <aside className="hidden w-64 shrink-0 lg:block">
            <FAQSidebar
              categories={filteredCategories}
              activeItemId={activeItemId}
              onItemClick={handleItemClick}
            />
          </aside>

          <main className="min-w-0 flex-1">
            {filteredCategories.length > 0 ? (
              <FAQContent
                categories={filteredCategories}
                onActiveItemChange={setActiveItemId}
              />
            ) : (
              <div className="rounded-xl border border-nofx-gold/20 bg-nofx-bg-lighter py-16 text-center">
                <p className="font-sans text-sm text-nofx-text-muted">
                  {tc('faqNoMatch', { term: searchTerm })}
                </p>
                <button
                  onClick={() => setSearchTerm('')}
                  className="mt-4 rounded-lg border border-nofx-gold/30 bg-nofx-gold/10 px-5 py-2 font-sans text-xs font-bold tracking-normal text-nofx-gold hover:bg-nofx-gold/20"
                >
                  {tc('faqClear')}
                </button>
              </div>
            )}
          </main>
        </div>
      </div>
    </DeepVoidBackground>
  )
}
