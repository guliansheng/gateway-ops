import { useEffect, useRef } from "react"
import { useLocation } from "react-router-dom"
import { apiFetch } from "@/lib/api"
import { isPublicAccessPath } from "@/lib/access-tracking"

type PageType = "admin" | "login" | "public"

/** HTTP audit covers reloads; this adds SPA navigation and actual login views. */
export function AccessPageReporter({ pageType }: { pageType: PageType }) {
  const { pathname } = useLocation()
  const lastReport = useRef("")
  useEffect(() => {
    const key = `${pathname}\0${pageType}`
    if (lastReport.current === key) return // React StrictMode effect replay
    lastReport.current = key
    const path = pageType === "public" ? "/public/access-events" : "/access-events"
    // Query strings and fragments are intentionally never reported.
    void apiFetch(path, {
      method: "POST",
      body: JSON.stringify({ path: pathname, page_type: pageType }),
      skipAuthErrorHandler: true,
      keepalive: true,
    }).catch(() => { /* Access-denied responses are handled by apiFetch's gate. */ })
  }, [pathname, pageType])
  return null
}

export function PublicAccessReporter() {
  const { pathname } = useLocation()
  return isPublicAccessPath(pathname) ? <AccessPageReporter pageType="public" /> : null
}
