import { Outlet, useLocation } from 'react-router-dom'
import { Bot } from 'lucide-react'
import Navbar from './Navbar'
import Footer from './Footer'
import AgentDrawer, { openAgentDrawer } from './AgentDrawer'
import { useAuth } from '@/context/AuthContext'

export default function Layout() {
  const { isAuthenticated } = useAuth()
  const location = useLocation()
  const showCustomerAssistant =
    isAuthenticated && !location.pathname.startsWith('/admin')

  return (
    <div className="min-h-screen flex flex-col bg-gray-50">
      <Navbar />
      <main className="flex-1">
        <Outlet />
      </main>
      <Footer />
      {showCustomerAssistant && (
        <>
          <button
            type="button"
            onClick={() => openAgentDrawer()}
            className="fixed bottom-6 right-6 z-40 inline-flex items-center gap-2 rounded-full bg-primary-600 px-4 py-3 text-sm font-semibold text-white shadow-lg hover:bg-primary-700 transition-colors"
          >
            <Bot className="h-5 w-5" />
            <span>Shopping &amp; Support Assistant</span>
            <span className="hidden sm:inline text-xs font-normal opacity-90">
              交易凑单·售后助手
            </span>
          </button>
          <AgentDrawer />
        </>
      )}
    </div>
  )
}
