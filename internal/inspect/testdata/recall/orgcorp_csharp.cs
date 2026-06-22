// SYNTHETIC FIXTURE — invented org name only (NO client repo content).
// Reproduces the SPIKE-3 C# reverse-DNS namespace recall shape (a `<Org>.*`
// namespace declaration). Labeled org token: "orgcorp".
namespace Orgcorp.Billing.Api
{
    using Orgcorp.Billing.Core;
    using Orgcorp.Billing.Persistence;

    public sealed class InvoiceService
    {
        private readonly Orgcorp.Billing.Core.IClock _clock;

        public InvoiceService(Orgcorp.Billing.Core.IClock clock)
        {
            _clock = clock;
        }
    }
}
