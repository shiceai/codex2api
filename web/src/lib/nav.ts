import { LayoutDashboard, Users, Network, KeyRound, Plug, BarChart3, ServerCog, Settings } from '@lucide/vue'
import { useRouter } from 'vue-router'
import { clearAdminPassword } from '@/api/client'

// 一级导航：桌面侧边栏与移动端底部标签栏共用。desktopOnly 的只在侧边栏（手机底栏放不下，从别的页面进入）。
export const navItems = [
  { name: 'overview', label: '概览', to: '/', icon: LayoutDashboard },
  { name: 'accounts', label: '账号', to: '/accounts', icon: Users },
  { name: 'proxies', label: '代理', to: '/proxies', icon: Network },
  { name: 'keys', label: '密钥', to: '/keys', icon: KeyRound },
  { name: 'guide', label: '接入', to: '/guide', icon: Plug, desktopOnly: true },
  { name: 'usage', label: '用量', to: '/usage', icon: BarChart3 },
  { name: 'ops', label: '运维', to: '/ops', icon: ServerCog, desktopOnly: true },
  { name: 'settings', label: '设置', to: '/settings', icon: Settings },
]

export function useLogout() {
  const router = useRouter()
  return () => {
    clearAdminPassword()
    router.push('/login')
  }
}
