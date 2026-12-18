-- Run after migrations with psql -v ON_ERROR_STOP=1 -f supabase/tests/subscription_grants.sql
BEGIN;
DO $$
DECLARE
    a text := encode(extensions.gen_random_bytes(32), 'hex');
    b text := encode(extensions.gen_random_bytes(32), 'hex');
    ref text := 'sub_' || a;
    origin text;
BEGIN
    INSERT INTO public.profiles(pubkey) VALUES (a), (b);
    FOREACH origin IN ARRAY ARRAY['l402', 'contextvm_cep8', 'admin_grant', 'promo',
                                    'self_hosted_account', 'partner', 'internal', 'trial'] LOOP
        INSERT INTO public.subscriber_entitlements(pubkey, tier, source, expires_at)
        VALUES (a, 'artisan', origin, now() + interval '1 day');
    END LOOP;

    INSERT INTO public.subscriber_entitlements(pubkey, tier, source, external_subscription_id, active_listing_cap, expires_at)
    VALUES (a, 'guildmaster', 'turnkey_account', ref, 690, now() + interval '1 day'),
           (b, 'guildmaster', 'turnkey_account', ref, 690, now() + interval '1 day'),
           (a, 'artisan', 'self_hosted_account', ref, 210, now() + interval '1 day');

    UPDATE public.subscriber_entitlements SET status = 'revoked'
    WHERE source = 'turnkey_account' AND external_subscription_id = ref AND pubkey = a;
    IF (SELECT count(*) FROM public.subscriber_entitlements
        WHERE status = 'active' AND external_subscription_id = ref) <> 2 THEN
        RAISE EXCEPTION 'Revoking one key must preserve its sibling and the other source';
    END IF;

    BEGIN
        INSERT INTO public.subscriber_entitlements(pubkey, tier, source, expires_at)
        VALUES (a, 'artisan', 'unknown', now() + interval '1 day');
        RAISE EXCEPTION 'Unexpected source accepted';
    EXCEPTION WHEN check_violation THEN NULL;
    END;
    BEGIN
        INSERT INTO public.subscriber_entitlements(pubkey, tier, source, external_subscription_id, expires_at)
        VALUES (a, 'artisan', 'turnkey_account', '  ', now() + interval '1 day');
        RAISE EXCEPTION 'Blank subscription reference accepted';
    EXCEPTION WHEN check_violation THEN NULL;
    END;
END;
$$;
ROLLBACK;
