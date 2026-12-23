package routing

// OpenAISubscriptionImageModel is the one image model a ChatGPT-subscription
// account serves through the Codex backend's images endpoints. It is the model
// name Codex itself sends and the one the account's catalog row carries.
const OpenAISubscriptionImageModel = "gpt-image-2"

// IsOpenAISubscriptionAccount reports whether acc is an OpenAI account signed
// in with a ChatGPT subscription (OAuth), the only OpenAI account that can
// reach the Codex backend; an api-key account serves no image rows on the
// vendor path.
func IsOpenAISubscriptionAccount(acc VendorAccount) bool {
	return acc.Vendor == VendorOpenAI && acc.AuthType == VendorAuthSubscription
}

// openAISubscriptionImageTarget builds the dispatch target of an OpenAI
// subscription image row for an images request of capability: the account's
// ordinary subscription target (ChatGPT backend, OAuth bearer resolved at
// dispatch, codex_cli_rs originator) narrowed to the openai_images flavor. The
// images relay has no endpoint mode, so ResponsesMode stays zero. ok is false
// for a row that does not list the capability's endpoint or an account that is
// not an OpenAI subscription (IsVendorImageModel).
func openAISubscriptionImageTarget(acc VendorAccount, m VendorAccountModel, model, apiFlavor, capability string) (Target, bool) {
	if !IsVendorImageModel(acc, m, capability) || !IsOpenAISubscriptionAccount(acc) {
		return Target{}, false
	}
	t := vendorSubscriptionOpenAITarget(acc, m, model, apiFlavor, "")
	t.APIFlavors = []string{APIFlavorOpenAIImages}
	return t, true
}
