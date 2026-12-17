-- Each row remains a grant to one pubkey. Several grants can share a billing reference.
ALTER TABLE public.subscriber_entitlements
    DROP CONSTRAINT subscriber_entitlements_source_check,
    ADD CONSTRAINT subscriber_entitlements_source_check CHECK (
        source IN ('l402', 'contextvm_cep8', 'admin_grant', 'promo',
                   'turnkey_account', 'self_hosted_account', 'partner', 'internal', 'trial')
    ),
    ADD COLUMN external_subscription_id text CHECK (
        external_subscription_id IS NULL OR
        (char_length(external_subscription_id) <= 255 AND external_subscription_id ~ '[^[:space:]]')
    );

COMMENT ON COLUMN public.subscriber_entitlements.external_subscription_id IS
    'Opaque upstream subscription reference scoped by source. Shared by independent per-key grants.';

CREATE INDEX idx_subscriber_entitlements_external_subscription
    ON public.subscriber_entitlements (source, external_subscription_id, pubkey)
    WHERE external_subscription_id IS NOT NULL;
