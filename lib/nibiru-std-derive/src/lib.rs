mod cw_serde;
mod generate_api;
mod query_responses;

use quote::ToTokens;
use syn::{parse_macro_input, DeriveInput, ItemEnum};

#[proc_macro_derive(QueryResponses, attributes(returns, query_responses))]
pub fn query_responses_derive(
    input: proc_macro::TokenStream,
) -> proc_macro::TokenStream {
    let input = parse_macro_input!(input as ItemEnum);

    let expanded =
        query_responses::query_responses_derive_impl(input).into_token_stream();

    proc_macro::TokenStream::from(expanded)
}

#[proc_macro]
pub fn write_api(input: proc_macro::TokenStream) -> proc_macro::TokenStream {
    let input = parse_macro_input!(input as generate_api::Options);

    let expanded = generate_api::write_api_impl(input).into_token_stream();

    proc_macro::TokenStream::from(expanded)
}

#[proc_macro]
pub fn generate_api(input: proc_macro::TokenStream) -> proc_macro::TokenStream {
    let input = parse_macro_input!(input as generate_api::Options);

    let expanded = generate_api::generate_api_impl(&input).into_token_stream();

    proc_macro::TokenStream::from(expanded)
}

#[proc_macro_attribute]
pub fn cw_serde(
    _attr: proc_macro::TokenStream,
    input: proc_macro::TokenStream,
) -> proc_macro::TokenStream {
    let input = parse_macro_input!(input as DeriveInput);

    let expanded = cw_serde::cw_serde_impl(input).into_token_stream();

    proc_macro::TokenStream::from(expanded)
}

/// Generates a Wasm entry point that delegates to the contract handler.
#[proc_macro_attribute]
pub fn entry_point(
    _attr: proc_macro::TokenStream,
    item: proc_macro::TokenStream,
) -> proc_macro::TokenStream {
    let function = parse_macro_input!(item as syn::ItemFn);
    entry_point_impl(function).into()
}

fn entry_point_impl(function: syn::ItemFn) -> proc_macro2::TokenStream {
    use quote::{format_ident, quote};
    let name = &function.sig.ident;
    let module = format_ident!("__wasm_export_{name}");
    let handler = format_ident!("do_{name}");
    let pointers: Vec<_> = (0..function.sig.inputs.len() - 1)
        .map(|i| format_ident!("ptr{i}"))
        .collect();
    quote! {
        #function
        #[cfg(target_arch = "wasm32")]
        mod #module {
            #[no_mangle]
            extern "C" fn #name(#(#pointers: u32),*) -> u32 {
                ::nibiru_std::cw::#handler(&super::#name, #(#pointers),*)
            }
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use quote::quote;
    use syn::parse_quote;

    #[test]
    fn entry_point_tokens() {
        let function = parse_quote! { fn execute(deps: DepsMut, env: Env, info: MessageInfo, msg: Msg) {} };
        let expected = quote! {
            fn execute(deps: DepsMut, env: Env, info: MessageInfo, msg: Msg) {}
            #[cfg(target_arch = "wasm32")]
            mod __wasm_export_execute {
                #[no_mangle]
                extern "C" fn execute(ptr0: u32, ptr1: u32, ptr2: u32) -> u32 {
                    ::nibiru_std::cw::do_execute(&super::execute, ptr0, ptr1, ptr2)
                }
            }
        };
        assert_eq!(entry_point_impl(function).to_string(), expected.to_string());
    }
}

use quote::quote;
use syn::ItemStruct;

// Derived from cw-storage-macro 1.2.0 (Apache-2.0).
#[proc_macro_attribute]
pub fn index_list(
    attr: proc_macro::TokenStream,
    item: proc_macro::TokenStream,
) -> proc_macro::TokenStream {
    let input = parse_macro_input!(item as ItemStruct);

    let ty = syn::Ident::new(&attr.to_string(), proc_macro2::Span::call_site());
    let struct_ty = input.ident.clone();

    let names = input
        .fields
        .clone()
        .into_iter()
        .map(|e| {
            let name = e.ident.unwrap();
            quote! { &self.#name }
        })
        .collect::<Vec<_>>();

    let expanded = quote! {
        #input

        impl ::nibiru_std::cw_state::IndexList<#ty> for #struct_ty<'_> {
            fn get_indexes(&'_ self) -> Box<dyn Iterator<Item = &'_ dyn ::nibiru_std::cw_state::Index<#ty>> + '_> {
                let v: Vec<&dyn ::nibiru_std::cw_state::Index<#ty>> = vec![#(#names),*];
                Box::new(v.into_iter())
            }
        }
    };

    proc_macro::TokenStream::from(expanded)
}
