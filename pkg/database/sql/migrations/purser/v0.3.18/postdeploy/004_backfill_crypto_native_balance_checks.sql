-- Deposit addresses issued before Purser wrote a balance-check row with each new address get one now, so the
-- scanner's bounded pick of due addresses covers them. Runs after rollout so it also covers addresses the previous
-- Purser issued during the rollout.
INSERT INTO purser.crypto_native_balance_checks (network, address, wallet_id)
SELECT DISTINCT ON (wallet.network, LOWER(wallet.wallet_address))
       wallet.network, LOWER(wallet.wallet_address), wallet.id
FROM purser.crypto_wallets wallet
ORDER BY wallet.network, LOWER(wallet.wallet_address), wallet.created_at, wallet.id
ON CONFLICT (network, address) DO NOTHING;
