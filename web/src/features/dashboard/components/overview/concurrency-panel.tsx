/*
Copyright (C) 2023-2026 QuantumNous

This program is free software: you can redistribute it and/or modify
it under the terms of the GNU Affero General Public License as
published by the Free Software Foundation, either version 3 of the
License, or (at your option) any later version.

This program is distributed in the hope that it will be useful,
but WITHOUT ANY WARRANTY; without even the implied warranty of
MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE. See the
GNU Affero General Public License for more details.

You should have received a copy of the GNU Affero General Public License
along with this program. If not, see <https://www.gnu.org/licenses/>.

For commercial licensing, please contact support@quantumnous.com
*/
import { useTranslation } from 'react-i18next'

import {
  Card,
  CardContent,
  CardHeader,
  CardTitle,
} from '@/components/ui/card'
import { Skeleton } from '@/components/ui/skeleton'
import {
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
} from '@/components/ui/table'
import { useConcurrency } from '@/features/performance-metrics/hooks/use-concurrency'
import { toIntlLocale } from '@/i18n/languages'

export function ConcurrencyPanel() {
  const { t, i18n } = useTranslation()
  const { data, lastUpdated, forbidden } = useConcurrency()

  if (forbidden) return null

  const models = data?.data.models ?? []
  const activeConnections = data?.data.active_connections ?? 0
  const lastUpdatedText = lastUpdated
    ? lastUpdated.toLocaleTimeString(
        toIntlLocale(i18n.resolvedLanguage || i18n.language)
      )
    : ''

  return (
    <Card>
      <CardHeader>
        <CardTitle>{t('Concurrency')}</CardTitle>
        {lastUpdated && (
          <p className='text-muted-foreground text-xs'>
            {t('Last updated')}: {lastUpdatedText}
          </p>
        )}
      </CardHeader>
      <CardContent className='space-y-4'>
        <div>
          <p className='text-muted-foreground text-xs'>
            {t('Active connections')}
          </p>
          {data ? (
            <p className='text-3xl font-semibold tabular-nums'>
              {activeConnections}
            </p>
          ) : (
            <Skeleton className='mt-1 h-9 w-20' />
          )}
        </div>
        {renderBody()}
      </CardContent>
    </Card>
  )

  function renderBody() {
    if (!data) return <Skeleton className='h-24 w-full' />
    if (models.length === 0) {
      return (
        <p className='text-muted-foreground text-sm'>
          {t('No concurrency data available')}
        </p>
      )
    }
    return (
      <Table>
        <TableHeader>
          <TableRow>
            <TableHead>{t('Model')}</TableHead>
            <TableHead>{t('In-flight')}</TableHead>
            <TableHead>{t('Successful requests')}</TableHead>
            <TableHead>{t('Failed requests')}</TableHead>
            <TableHead>{t('Output tokens')}</TableHead>
          </TableRow>
        </TableHeader>
        <TableBody>
          {models.map((model) => (
            <TableRow key={model.model}>
              <TableCell>{model.model}</TableCell>
              <TableCell>{model.in_flight}</TableCell>
              <TableCell>{model.requests_success}</TableCell>
              <TableCell>{model.requests_error}</TableCell>
              <TableCell>{model.output_tokens_total}</TableCell>
            </TableRow>
          ))}
        </TableBody>
      </Table>
    )
  }
}
