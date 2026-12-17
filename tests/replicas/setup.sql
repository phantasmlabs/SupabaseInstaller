CREATE TABLE public.receipts (
  id integer PRIMARY KEY,
  owner_id uuid NOT NULL DEFAULT auth.uid(),
  amount integer NOT NULL CHECK (amount = id * 3)
);
ALTER TABLE public.receipts ENABLE ROW LEVEL SECURITY;
REVOKE ALL ON public.receipts FROM PUBLIC, anon, authenticated;
GRANT SELECT, INSERT ON public.receipts TO authenticated;
CREATE POLICY read_own ON public.receipts FOR SELECT TO authenticated USING (owner_id = auth.uid());
CREATE POLICY write_own ON public.receipts FOR INSERT TO authenticated WITH CHECK (owner_id = auth.uid());
