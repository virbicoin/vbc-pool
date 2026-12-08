"use client";
import TimeAgo from "@/components/TimeAgo";
import { Payment } from "@/lib/api";
import { poolConfig, shannonToCoin } from "@/lib/poolConfig";
import { ArrowTopRightOnSquareIcon, BanknotesIcon, ClockIcon } from "@heroicons/react/24/outline";
import { useTranslation } from "@/components/I18nProvider";

interface PaymentsTableProps {
  payments: Payment[];
}

export default function PaymentsTable({ payments }: PaymentsTableProps) {
  const { t } = useTranslation();

  if (payments.length === 0) {
    return (
      <div className="text-center py-12">
        <BanknotesIcon className="w-12 h-12 text-gray-600 mx-auto mb-4" />
        <p className="text-gray-400">{t("common.noData")}</p>
      </div>
    );
  }

  // A phone shows the transaction and the amount shortened (the whole ones are in the tooltips) and
  // the time under the transaction, so that the table fits the screen without scrolling sideways
  const txText = (tx: string) => (
    <>
      <span className="hidden xl:inline">{tx}</span>
      <span className="hidden sm:inline xl:hidden">
        {tx.slice(0, 10)}...{tx.slice(-8)}
      </span>
      <span className="sm:hidden">
        {tx.slice(0, 6)}...{tx.slice(-4)}
      </span>
    </>
  );

  return (
    <div className="overflow-x-auto">
      <table className="w-full">
        <thead>
          <tr className="border-b border-gray-700">
            <th className="hidden sm:table-cell px-2 sm:px-4 py-3 text-left text-xs font-semibold text-gray-400 uppercase tracking-wider">
              <span className="flex items-center gap-2">
                <ClockIcon className="w-4 h-4" />
                {t("payments.time")}
              </span>
            </th>
            <th className="px-2 sm:px-4 py-3 text-left text-xs font-semibold text-gray-400 uppercase tracking-wider">
              {t("payments.txId")}
            </th>
            <th className="px-2 sm:px-4 py-3 text-left text-xs font-semibold text-gray-400 uppercase tracking-wider">
              <span className="flex items-center gap-2">
                <BanknotesIcon className="w-4 h-4" />
                {t("payments.amount")}
              </span>
            </th>
          </tr>
        </thead>
        <tbody className="divide-y divide-gray-700/50">
          {payments.map((payment, index) => {
            const amount = shannonToCoin(payment.amount);
            return (
              <tr
                key={payment.tx}
                className={`hover:bg-gray-700/30 transition-colors ${index % 2 === 0 ? "bg-gray-800/30" : "bg-gray-800/10"}`}
              >
                <td className="hidden sm:table-cell px-2 sm:px-4 py-3 text-gray-300 text-sm">
                  <TimeAgo timestamp={payment.timestamp} />
                </td>
                <td className="px-2 sm:px-4 py-3">
                  {poolConfig.links.explorer ? (
                    <a
                      href={`${poolConfig.links.explorer}/tx/${payment.tx}`}
                      target="_blank"
                      rel="noopener noreferrer"
                      title={payment.tx}
                      className="inline-flex items-center gap-2 font-mono text-sm text-blue-400 hover:text-blue-300 transition-colors group"
                    >
                      {txText(payment.tx)}
                      <ArrowTopRightOnSquareIcon className="hidden sm:block w-4 h-4 opacity-0 group-hover:opacity-100 transition-opacity" />
                    </a>
                  ) : (
                    <span className="font-mono text-sm text-gray-400" title={payment.tx}>
                      {txText(payment.tx)}
                    </span>
                  )}
                  <div className="sm:hidden mt-1 text-xs text-gray-400">
                    <TimeAgo timestamp={payment.timestamp} agoOnly />
                  </div>
                </td>
                <td className="px-2 sm:px-4 py-3">
                  <span
                    title={`${amount.toFixed(8)} ${poolConfig.coin.symbol}`}
                    className={`inline-flex items-center gap-1 px-2.5 py-1 rounded-md text-sm font-medium border ${
                      amount >= 1
                        ? "bg-green-900/30 text-green-300 border-green-700/50"
                        : amount >= 0.1
                          ? "bg-blue-900/30 text-blue-300 border-blue-700/50"
                          : "bg-gray-700/50 text-gray-300 border-gray-600/50"
                    }`}
                  >
                    <span className="hidden sm:inline">{amount.toFixed(8)}</span>
                    <span className="sm:hidden">{amount.toFixed(4)}</span>
                    <span className="hidden sm:inline">{poolConfig.coin.symbol}</span>
                  </span>
                </td>
              </tr>
            );
          })}
        </tbody>
      </table>
    </div>
  );
}
